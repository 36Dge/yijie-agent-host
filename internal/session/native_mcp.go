package session

// This is a bounded display projection of complete native Items. It owns no
// call lifecycle, retry, content accumulator, or persistent MCP result store.
import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	web "github.com/36Dge/yijie-agent-host/internal/contracts/builtinweb"
	media "github.com/36Dge/yijie-agent-host/internal/contracts/mediageneration"
	legacy "github.com/36Dge/yijie-agent-host/internal/contracts/nativeconversation"
	native "github.com/36Dge/yijie-agent-host/internal/contracts/nativeconversationv6"
)

var nativeMcpIdentifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
var nativeMcpASIN = regexp.MustCompile(`^[A-Z0-9]{10}$`)

func projectNativeMcp(wire nativeWireItem, out *native.NativeItem, searchDetails bool) {
	display := &native.NativeMcpDisplay{ResultKind: native.Absent, Texts: []native.NativeMcpText{}, Diagnostics: []native.NativeMcpDisplayDiagnostics{}}
	out.Mcp = display
	diagnostic := func(code native.NativeMcpDisplayDiagnostics) {
		out.Availability = native.NativeItemAvailabilityPartial
		for _, existing := range display.Diagnostics {
			if existing == code {
				return
			}
		}
		display.Diagnostics = append(display.Diagnostics, code)
	}
	if len(wire.Server) <= 64 && nativeMcpIdentifier.MatchString(wire.Server) && !v5SensitiveCommandLine(wire.Server) {
		display.Server = &wire.Server
	} else {
		diagnostic(native.IdentityUnavailable)
	}
	if (wire.Server == "yijie_market" && safeMarketToolName(wire.Tool)) ||
		(len(wire.Tool) <= 128 && nativeMcpIdentifier.MatchString(wire.Tool) && !v5SensitiveCommandLine(wire.Tool)) {
		display.Tool = &wire.Tool
	} else {
		diagnostic(native.IdentityUnavailable)
	}
	// This local tool has a closed, content-free receipt. Paths and file bytes
	// remain in the ingestion authority, not the native display projection.
	if wire.Server == "yijie_artifacts" && wire.Tool == "publish_artifact" {
		out.ToolLabel = nativeString("登记聊天产物")
		out.ArgumentsSummary = nativeString("接收本轮工作区生成的文件")
		if len(wire.Result) > 0 && string(wire.Result) != "null" {
			var result struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"isError"`
			}
			if json.Unmarshal(wire.Result, &result) == nil && !result.IsError && len(result.Content) == 1 {
				var receipt struct {
					ArtifactID string `json:"artifact_id"`
					Status     string `json:"status"`
				}
				if json.Unmarshal([]byte(result.Content[0].Text), &receipt) == nil && isCanonicalNonZeroUUID(receipt.ArtifactID) && receipt.Status == "staged" {
					display.ResultKind = native.Text
					display.Texts = []native.NativeMcpText{{Index: 0, Text: "产物已登记"}}
					out.ResultSummary = nativeString("产物已登记")
					return
				}
			}
			display.ResultKind = native.Omitted
		}
		return
	}
	if wire.Server == "yijie_media" && wire.Tool == media.ToolName {
		nativeOperationDisplay(out, "生成图片", "易界内置")
		out.ArgumentsSummary = nativeString("生成一张图片")
		if issue := imageInputSummary(wire.Arguments); issue != "" {
			// A native interrupt can precede the tool result. The arguments
			// remain authoritative on both the live item and history replay.
			nativeOperationDisplay(out, "生成图片 · "+issue, "易界内置")
			out.ArgumentsSummary = nativeString(issue)
		}
		if len(wire.Result) == 0 || string(wire.Result) == "null" {
			return
		}
		var envelope struct {
			Structured json.RawMessage `json:"structuredContent"`
		}
		var receipt media.GenerateResult
		if json.Unmarshal(wire.Result, &envelope) != nil || json.Unmarshal(envelope.Structured, &receipt) != nil || receipt.Validate() != nil {
			display.ResultKind = native.Omitted
			out.ResultSummary = nativeString("生图结果暂未确认")
			return
		}
		label := "生图服务暂不可用"
		switch receipt.Code {
		case media.GenerateCodeOk:
			label = "图片已生成，正在确认交付"
			if receipt.Status == media.GenerateStatusCommitted {
				label = "图片已交付"
			}
		case media.GenerateCodeExpertRequired:
			label = "已选专家；不会调用内置生图"
		case media.GenerateCodeStatePending:
			label = "图片生成正在处理中"
		case media.GenerateCodeOutcomeUnknown:
			label = "生成结果暂未确认，未重复提交"
		case media.GenerateCodeCancelled:
			label = "图片生成已停止"
		case media.GenerateCodeInputUnsupported:
			label = "当前图片输入不受支持"
		case media.GenerateCodeContentRejected:
			label = "生成内容未获接受"
		case media.GenerateCodeGenerationFailed:
			label = "图片生成失败"
		case media.GenerateCodeOperationConflict:
			label = "本轮已有生成请求，未重复提交"
		}
		display.ResultKind = native.Text
		display.Texts = []native.NativeMcpText{{Index: 0, Text: label}}
		out.ResultSummary = nativeString(label)
		return
	}
	if projectNativeVideo(wire, out) {
		return
	}
	if wire.Server == "yijie_market" {
		result := projectMarketResult(wire.Result)
		if len(wire.Arguments) > 0 {
			out.ArgumentsSummary = nativeString("参数不可展示")
			diagnostic(native.ArgumentsUnavailable)
		}
		if wire.DurationMS != nil && *wire.DurationMS >= 0 {
			out.DurationMs = wire.DurationMS
		}
		out.ToolLabel = nativeString("连接器工具")
		if display.Tool != nil {
			out.ToolLabel = display.Tool
		}
		if result.isError {
			out.Status = nativeString(native.NativeItemStatusFailed)
		}
		if result.unsupported {
			display.ResultKind = native.Unsupported
			diagnostic(native.ResultUnavailable)
			return
		}
		if len(wire.Result) == 0 {
			return
		}
		if string(wire.Result) == "null" {
			display.ResultKind = native.Null
			return
		}
		display.ResultKind = native.Empty
		display.Texts = append(display.Texts, result.content...)
		if len(display.Texts) > 0 {
			display.ResultKind = native.Text
		} else if result.truncated {
			display.ResultKind = native.Omitted
		}
		// v6 indexes are original native content positions. Never invent a text
		// block for structuredContent; the market observation exposes its JSON.
		structuredOnly := result.source != nil && *result.source == "structured"
		if structuredOnly || result.structured != nil {
			diagnostic(native.UnsupportedContent)
			if len(display.Texts) == 0 {
				display.ResultKind = native.Unsupported
			}
		}
		if result.truncated {
			diagnostic(native.ContentTruncated)
		}
		if result.redacted {
			diagnostic(native.ContentRedacted)
		}
		out.ResultSummary = nativeString("结果已接收")
		if structuredOnly {
			out.ResultSummary = nativeString("结构化结果已接收")
		}
		return
	}
	out.ToolLabel = nativeString("工具调用")
	if display.Server != nil && display.Tool != nil {
		out.ToolLabel = nativeString(wire.Server + " / " + wire.Tool)
	}
	if wire.DurationMS != nil && *wire.DurationMS >= 0 {
		out.DurationMs = wire.DurationMS
	}
	if wire.Server == web.ServerName && (wire.Tool == string(web.KimiWebSearchPro) || wire.Tool == string(web.KimiWebFetch)) {
		display.SearchReceipt = webOperationFact(wire.Result, wire.Tool)
	}
	if (searchDetails || display.SearchReceipt != nil) && wire.Server == web.ServerName && wire.Tool == string(web.KimiWebSearchPro) {
		projectDeepWebSearch(wire, out, diagnostic)
		return
	}
	if searchDetails && wire.Server == web.ServerName && wire.Tool == string(web.KimiWebFetch) {
		projectWebFetch(wire, out, diagnostic)
		return
	}
	if projectNativeResourceDiscovery(wire, out, diagnostic) {
		return
	}
	var args map[string]json.RawMessage
	var asin, site string
	if wire.Server == "sorftime" && wire.Tool == "product_detail" &&
		json.Unmarshal(wire.Arguments, &args) == nil && len(args) == 2 &&
		json.Unmarshal(args["asin"], &asin) == nil && nativeMcpASIN.MatchString(asin) &&
		json.Unmarshal(args["amz_site"], &site) == nil && site == "US" {
		out.ArgumentsSummary = nativeString("ASIN: " + asin + " · 站点: US")
	} else if len(wire.Arguments) > 0 {
		out.ArgumentsSummary = nativeString("参数不可展示")
		diagnostic(native.ArgumentsUnavailable)
	}
	if len(wire.Result) == 0 {
		return
	}
	if string(wire.Result) == "null" {
		display.ResultKind = native.Null
		return
	}
	out.ResultSummary = nativeString("结果已接收") // Metadata retains its v1 meaning.
	if wire.Server != "sorftime" || wire.Tool != "product_detail" {
		display.ResultKind = native.Omitted
		diagnostic(native.ResultUnavailable)
		return
	}
	var result struct {
		Content    []json.RawMessage `json:"content"`
		Structured json.RawMessage   `json:"structuredContent"`
	}
	if json.Unmarshal(wire.Result, &result) != nil || result.Content == nil {
		display.ResultKind = native.Omitted
		diagnostic(native.ResultUnavailable)
		return
	}
	display.ResultKind = native.Empty
	remaining := nativeTextLimit
	unsupported, omitted := false, false
	for index, raw := range result.Content {
		if index >= 32 {
			omitted = true
			diagnostic(native.ContentLimit)
			break
		}
		var block struct {
			Type string  `json:"type"`
			Text *string `json:"text"`
		}
		if json.Unmarshal(raw, &block) != nil || block.Type != "text" || block.Text == nil {
			diagnostic(native.UnsupportedContent)
			unsupported = true
			continue
		}
		// Whole-block redaction MUST precede truncation. Preserve the original
		// content index even when preceding non-text blocks are omitted.
		clean := redactV5CommandText(*block.Text)
		if clean != *block.Text {
			diagnostic(native.ContentRedacted)
		}
		if strings.ContainsRune(clean, 0) || (*block.Text != "" && clean == "") {
			omitted = true
			diagnostic(native.ResultUnavailable)
			continue
		}
		bounded, truncated := truncateV5UTF8(clean, remaining)
		if truncated {
			diagnostic(native.ContentTruncated)
		}
		if remaining == 0 && clean != "" {
			omitted = true
			diagnostic(native.ContentLimit)
			continue
		}
		display.Texts = append(display.Texts, native.NativeMcpText{Index: index, Text: bounded})
		remaining -= len(bounded)
	}
	if len(result.Structured) > 0 && string(result.Structured) != "null" {
		unsupported = true
		diagnostic(native.UnsupportedContent)
	}
	if len(display.Texts) > 0 {
		display.ResultKind = native.Text
	} else if omitted {
		display.ResultKind = native.Omitted
	} else if unsupported {
		display.ResultKind = native.Unsupported
	}
	// JSON escaping can exceed the existing 1 MiB event limit even when the
	// text satisfies its UTF-8 limit. Bound this complete object, preserving
	// native identity/status and indexes, before it reaches the shared hub.
	for {
		encoded, err := json.Marshal(out)
		if err == nil && len(encoded) <= maxRetainedEventDataBytes-(32<<10) {
			break
		}
		diagnostic(native.ContentLimit)
		index := -1
		for i := len(display.Texts) - 1; i >= 0; i-- {
			if display.Texts[i].Text != "" {
				index = i
				break
			}
		}
		if index < 0 {
			break
		} // The bounded metadata-only shape fits the reserve.
		value, _ := truncateV5UTF8(display.Texts[index].Text, len(display.Texts[index].Text)/2)
		if value == "" {
			display.Texts = append(display.Texts[:index], display.Texts[index+1:]...)
			if len(display.Texts) == 0 {
				display.ResultKind = native.Omitted
			}
		} else {
			display.Texts[index].Text = value
		}
	}
}

func imageInputSummary(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var input media.GenerateInput
	if json.Unmarshal(raw, &input) == nil {
		return ""
	}
	var args map[string]json.RawMessage
	_ = json.Unmarshal(raw, &args)
	var prompt string
	if json.Unmarshal(args["prompt"], &prompt) != nil || strings.TrimSpace(prompt) == "" || strings.ContainsRune(prompt, 0) {
		return "缺少有效的图片描述"
	}
	if n := utf8.RuneCountInString(prompt); n > media.PromptMaxCharacters {
		return fmt.Sprintf("图片描述共 %d 个字符，上限为 %d 个字符", n, media.PromptMaxCharacters)
	}
	if flag := string(args["use_current_reference"]); flag != "true" && flag != "false" {
		return "参考图选择须为布尔值，纯文字生图使用 false"
	}
	return "仅接受图片描述和参考图选择两个字段"
}

// Keep the retired wire family's closed shape. This adapter strips only the
// v2 display extension; it never mutates the shared native event buffer.
func LegacyNativeEvent(event Event) Event {
	event = NativeEventV8(event)
	event.SchemaVersion = 7
	if event.Payload.Native == nil {
		return event
	}
	encoded, _ := json.Marshal(event.Payload.Native)
	var copy native.NativeNotification
	_ = json.Unmarshal(encoded, &copy)
	strip := func(item *native.NativeItem) {
		if item.Mcp != nil {
			item.Mcp = nil
			item.ToolLabel = nativeString("工具调用")
			if item.ArgumentsSummary != nil {
				item.ArgumentsSummary = nativeString("参数已隐藏")
			}
			item.DurationMs = nil
			item.Availability = native.NativeItemAvailabilityPartial
		}
	}
	if copy.Item != nil {
		strip(copy.Item)
	}
	if copy.Turn != nil {
		for i := range copy.Turn.Items {
			strip(&copy.Turn.Items[i])
		}
	}
	event.Payload.Native = &copy
	return event
}

func (s *Service) ReadNativeThread(ctx context.Context, sessionID string) (legacy.NativeThreadSnapshot, error) {
	value, err := s.ReadNativeThreadV6(ctx, sessionID)
	if err != nil {
		return legacy.NativeThreadSnapshot{}, err
	}
	for i := range value.Turns {
		notification := native.NativeNotification{Turn: &value.Turns[i]}
		event := LegacyNativeEvent(Event{Payload: EventPayload{Native: &notification}})
		value.Turns[i] = *event.Payload.Native.Turn
	}
	value.SchemaVersion = 1
	data, err := json.Marshal(value)
	var result legacy.NativeThreadSnapshot
	if err == nil {
		err = json.Unmarshal(data, &result)
	}
	return result, err
}
