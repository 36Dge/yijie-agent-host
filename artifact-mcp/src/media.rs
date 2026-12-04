//! Application-owned media MCP; the Host retains admission, provider and Artifact ownership.
use crate::Startup;
use rmcp::{ErrorData, RoleServer, ServerHandler, model::*, service::RequestContext};
use serde::Deserialize;
use serde_json::Value;
use std::{sync::Arc, time::Duration};

#[allow(dead_code)]
mod wire {
    include!("media_types.gen.rs");
}

#[derive(Clone)]
pub(crate) struct MediaGateway {
    config: Arc<Startup>,
    client: reqwest::Client,
}

fn unavailable() -> ErrorData {
    ErrorData::internal_error(
        "易界内置生图状态暂未确认。请直接报告状态，结束本次生图；不要重试或改用本地命令。",
        None,
    )
}

fn image_input(arguments: serde_json::Map<String, Value>) -> Result<wire::GenerateInput, String> {
    let value = Value::Object(arguments);
    wire::GenerateInput::deserialize(&value).map_err(|_| {
        let limit = wire::PROMPT_MAX_CHARACTERS;
        let reason = match value.get("prompt").and_then(Value::as_str) {
            None => "缺少字符串字段 prompt".into(),
            Some(prompt) if prompt.chars().count() > limit => {
                format!(
                    "图片描述共 {} 个字符，上限为 {limit} 个字符",
                    prompt.chars().count()
                )
            }
            Some(prompt) if prompt.trim().is_empty() || prompt.contains('\0') => {
                "图片描述为空或含有不可用字符".into()
            }
            _ if !value
                .get("use_current_reference")
                .is_some_and(Value::is_boolean) =>
            {
                "use_current_reference 必须是布尔值，纯文字生图使用 false".into()
            }
            _ => "只接受 prompt 和 use_current_reference 两个字段".into(),
        };
        format!("{reason}。此次调用未提交生成。请直接报告原因，勿重试、换参数或执行本地命令。")
    })
}

impl MediaGateway {
    pub(crate) fn new(config: Arc<Startup>) -> Result<Self, reqwest::Error> {
        Ok(Self {
            config,
            client: reqwest::Client::builder()
                .no_proxy()
                .redirect(reqwest::redirect::Policy::none())
                .timeout(Duration::from_secs(145))
                .build()?,
        })
    }
}

impl ServerHandler for MediaGateway {
    fn get_info(&self) -> ServerInfo {
        ServerInfo::new(ServerCapabilities::builder().enable_tools().build())
            .with_server_info(Implementation::new("yijie-media", "0.1.0"))
    }

    async fn list_tools(
        &self,
        _: Option<PaginatedRequestParams>,
        _: RequestContext<RoleServer>,
    ) -> Result<ListToolsResult, ErrorData> {
        let schema: serde_json::Value = serde_json::from_str(include_str!(
            "../../api/schemas/media-generation-v1.schema.json"
        ))
        .map_err(|_| unavailable())?;
        let tool = Tool::new(
            wire::TOOL_NAME,
            wire::TOOL_DESCRIPTION,
            Arc::new(
                schema["$defs"]["GenerateInput"]
                    .as_object()
                    .ok_or_else(unavailable)?
                    .clone(),
            ),
        )
        .with_annotations(
            ToolAnnotations::new()
                .read_only(false)
                .destructive(false)
                .idempotent(false)
                .open_world(true),
        );
        let mut tools = vec![tool];
        tools.extend(crate::video::tools()?);
        Ok(ListToolsResult {
            tools,
            ..Default::default()
        })
    }

    async fn call_tool(
        &self,
        request: CallToolRequestParams,
        context: RequestContext<RoleServer>,
    ) -> Result<CallToolResult, ErrorData> {
        if crate::video::is_tool(&request.name) {
            return crate::video::call(&self.config, &self.client, request, context).await;
        }
        if request.name != wire::TOOL_NAME {
            return Err(unavailable());
        }
        let thread = context
            .meta
            .0
            .get("threadId")
            .and_then(|v| v.as_str())
            .ok_or_else(unavailable)?;
        let turn = context
            .meta
            .0
            .get("x-codex-turn-metadata")
            .and_then(|v| v.get("turn_id"))
            .and_then(|v| v.as_str())
            .ok_or_else(unavailable)?;
        let capability = self.config.media.as_ref().ok_or_else(unavailable)?;
        let input = match image_input(request.arguments.unwrap_or_default()) {
            Ok(input) => input,
            Err(reason) => {
                let rejection = wire::RejectInputRequest {
                    thread_id: thread.into(),
                    turn_id: turn.into(),
                };
                rejection.validate().map_err(|_| unavailable())?;
                // Keep the tool pending until the Host has stopped this exact turn.
                // Only native identity crosses the bridge, never rejected arguments.
                let notification = self
                    .client
                    .post(format!(
                        "{}{}",
                        self.config.host_origin,
                        wire::REJECT_INPUT_PATH
                    ))
                    .bearer_auth(&capability.host_token)
                    .json(&rejection)
                    .timeout(Duration::from_secs(20))
                    .send();
                let confirmed = tokio::select! {
                    _ = context.ct.cancelled() => false,
                    response = notification => response.is_ok_and(|r| r.status() == reqwest::StatusCode::NO_CONTENT),
                };
                let message = if confirmed {
                    reason
                } else {
                    format!("{reason} 宿主未确认本轮停止状态。")
                };
                return Err(ErrorData::invalid_params(message, None));
            }
        };
        let body = wire::GenerateRequest {
            thread_id: thread.into(),
            turn_id: turn.into(),
            input,
        };
        body.validate().map_err(|_| unavailable())?;
        let send = self
            .client
            .post(format!("{}{}", self.config.host_origin, wire::PRIVATE_PATH))
            .bearer_auth(&capability.host_token)
            .json(&body)
            .send();
        let mut response = tokio::select! {
            _ = context.ct.cancelled() => return Err(unavailable()),
            result = send => result.map_err(|_| unavailable())?,
        };
        if !response.status().is_success() {
            return Ok(CallToolResult::error(vec![Content::text(
                "生图请求未获准。请报告状态；不要换用脚本、索取Key或重复生成。",
            )]));
        }
        let mut bytes = Vec::new();
        loop {
            let chunk = tokio::select! {
                _ = context.ct.cancelled() => return Err(unavailable()),
                result = response.chunk() => result.map_err(|_| unavailable())?,
            };
            let Some(chunk) = chunk else { break };
            if bytes.len() + chunk.len() > 16 << 10 {
                return Err(unavailable());
            }
            bytes.extend_from_slice(&chunk);
        }
        let receipt: wire::GenerateResult =
            serde_json::from_slice(&bytes).map_err(|_| unavailable())?;
        let success = receipt.code == wire::GenerateCode::Ok;
        let instruction = match receipt.next_action {
            wire::NextAction::CheckArtifact => {
                "图片已生成。staged仅表示暂存；使用现有get_artifact_status核对提交，不要重新生成。"
            }
            wire::NextAction::UseExpert => {
                "本次仅可使用已选专家的MCP工具；不可用时报告原因，不切换内置生图。"
            }
            wire::NextAction::ReportFailure => {
                "如实报告返回状态。未知结果、取消或失败不授权重新提交；不要使用CLI或索取供应商Key。"
            }
        };
        let mut result =
            CallToolResult::structured(serde_json::to_value(&receipt).map_err(|_| unavailable())?);
        result.content.push(Content::text(instruction));
        result.is_error = Some(!success);
        Ok(result)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn image_prompt_boundaries_and_closed_arguments() {
        let parse = |value: Value| image_input(value.as_object().unwrap().clone());
        let limit = wire::PROMPT_MAX_CHARACTERS;
        let exact = "🟦".repeat(limit);
        let valid = parse(json!({"prompt":exact, "use_current_reference":false})).unwrap();
        assert_eq!(valid.prompt, exact);
        assert!(!valid.use_current_reference);
        assert!(parse(json!({"prompt":"瓶身保留「蓝」", "use_current_reference":true})).is_ok());
        for (input, message) in [
            (
                json!({"prompt":"蓝".repeat(1737),"use_current_reference":false}),
                "1737 个字符，上限为 1500",
            ),
            (
                json!({"prompt":"🟦".repeat(limit + 1),"use_current_reference":false}),
                "1501 个字符",
            ),
            (
                json!({"description":"普通杯子", "use_current_reference":false}),
                "字符串字段 prompt",
            ),
            (
                json!({"prompt":"普通杯子", "use_current_reference":"false"}),
                "必须是布尔值",
            ),
            (json!({"prompt":"普通杯子"}), "必须是布尔值"),
            (
                json!({"prompt":"  ", "use_current_reference":false}),
                "描述为空",
            ),
            (
                json!({"prompt":"普通杯子", "use_current_reference":false, "aspect_ratio":"4:5"}),
                "两个字段",
            ),
        ] {
            let error = parse(input).unwrap_err();
            assert!(
                error.contains(message) && error.contains("勿重试") && !error.contains("普通杯子")
            );
        }
    }
}
