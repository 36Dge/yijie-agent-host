# Security Policy

本地原生命令审批：只有原始 command 回调提供了可完整展示的 execpolicy 前缀，才允许当前任务通过 owner-only v3 接口选择“允许类似命令”。前端不能传入规则，连接器和 Guardian 不走此选项。Host 只在用户明确选择后为 Codex 准备私有追加目标；规则内容、匹配和持久化均归 Codex。旧 FEAT-137 文件继续精确核验，未知文件不被采纳或覆盖。兼容和降级限制见相邻 Contracts 的 `docs/runtime-approval-choices.md`。

FEAT-164 搜索来源 URL 的 opaque-token 检查以 hostname、逐路径段、逐 query key/value、fragment
为边界；先按原始 URL 分隔符分段再解码，编码分隔符仍属于同一组件。全局日志/命令脱敏及
URL 全文的 bearer、敏感名称、JWT、AWS、PEM、控制字符拒绝保持不变；HTTP(S)、无 userinfo、
host/长度限制和去重保持不变。单一长标识仍保守隐藏，过滤必须保留 partial，不能改写来源地址。
契约说明和普通样例由固定 Contracts commit 同步，不使用域名白名单，不改变网络或授权策略。

FEAT-157 grant 与 market 审批只接受 Native 独占 stdin/stdout，HTTP bearer/Trace 不授执行权。Host 控制单一 canonical worker；随机内部能力仅传此 worker 与经核验的同 generation Runtime，并从工具环境精确排除。平台凭据只留 worker Keyring，provider-only 不启动 Runtime。EOF 先关闭准入再正常退出；超时不重发，STOP_PENDING 保留所有权，不强杀或复活。当前真实工具资格边界见[产品接线记录](docs/market-product-integration.md)。

FEAT-156仅在local/demo_fast启用受管双模型profile：Kimi K3固定max，MiniMax M3保留high。Kimi凭据从独立环境或owner-only普通文件读取，只注入受管Runtime，排除工具子进程环境；不进入renderer、bbolt、事件或日志。profile/model/provider/effort由闭集目录和持久快照核对，不接受任意URL或密钥。模型切换继续校验scope、revision、空闲状态和原操作回执；计划模型变化必须重新审阅，旧grant/run摘要不改。Runtime0004/0005只接受精确产物，input-only空工具集、沙箱和权限审批保持，错误或未知结果不自动换模型或重发。实际本地资格见元仓FEAT-156验收包，非生产发布。

FEAT-155只读恢复仅在精确local/demo_fast注册，保持既有owner-only loopback bearer；不把可变Trace tenant/user视为资源授权，Desktop native须在消费时校验本地scope。返回当前Host实例不能作为历史执行generation或终止证明；unknown不重投。详细边界见[只读恢复](docs/scheduled-task-recovery.md)。

`yijie-agent-host` 不直接持有电商平台 token。所有高风险工具调用必须经过策略检查、用户审批和审计日志。

FEAT-164 report63 recognizes one additional exact historical managed K3 catalog,
with recorded producer/catalog/artifact digests, under the existing explicit
predecessor approval. This does not accept arbitrary prompt edits, rewrite v1 or
trust files, import the other feature's implementation, or enable any model call.

Runtime Baseline 2 可在内存中持有用户显式配置的 MiniMax 模型 API Key，并只通过 `MINIMAX_API_KEY` 传给受管 Runtime 子进程。推荐来源是 owner-only 原始 Key 文件；Host 拒绝符号链接、组/其他用户可读文件、过大内容和换行控制字符。Key 不写入 Runtime 配置、Host bbolt、事件、状态或日志。

Host 会在独立状态目录生成 256-bit 本机 API token，文件权限为 `0600`。会话和 SSE API 要求 bearer token；health/readiness/status 只返回脱敏诊断信息。Host 只监听 loopback，但 loopback 不是认证替代品。

该 bearer 与 MiniMax Key 都是 Desktop 自动管理的机器凭据，不是用户登录。local `demo_fast` 可以零用户
凭据直达业务页面，但不能删除 Host loopback bearer。Desktop 启动 Host 时还传入与真实 PPID 精确匹配的
parent PID；值不匹配即拒绝启动，父进程消失后 Host 自行关闭，避免残留 listener 阻断下次启动。

FEAT-129 Skill 管理只在显式 `YIJIE_ENV=local`、`YIJIE_LOCAL_PROFILE=demo_fast` 且 bundle/install 根同时通过规范绝对路径、不重叠、owner 与祖先不可替换检查时启用。当时 Demo 桌面端自动携带 owner-only bearer。日常账号版通过短信认证进入个人工作空间，属主和租户权限由账号服务核定。Host 仍固定按 bearer `401`、capability `403`、请求/服务校验的顺序执行。安装源、manifest 与 archive 拒绝 group/other writable，受管状态使用 owner-only 权限；解包会拒绝路径穿越、绝对路径、反斜杠、符号链接、特殊文件、额外嵌套 `SKILL.md`、Unicode/大小写碰撞和超限内容，并通过同一受管根中的 staging/rollback 与目录 fsync 完成原子提交。Runtime 只注册 catalog 中 receipt 有效的具体 Skill 目录；清单外、损坏或外部注入的目录不注册。卸载只处理清单控制的受管副本，且先确认 Runtime 不可见，不删除 bundle source。

Baseline 2 固定 Runtime 为 `read-only`、`approvalPolicy=never`，不接 MCP 或命令审批。动态工具默认关闭；只有
`YIJIE_FEAT128_IMAGE_GENERATION_ENABLED=true` 且 local + MiniMax + multimodal v2 + v3 Artifact 条件同时成立时，
才注册单一 `generate_image` 反向调用，其余 Runtime 反向请求仍默认拒绝。模型参数不能提供参考图片：Host 只使用
当前轮经校验的单张 PNG/JPEG 附件。生成结果先校验 base64、MIME、尺寸和大小，再写入 encrypted Artifact spool；
图片 bytes、Key、prompt 和 provider 原始错误不进入 Runtime 响应、SSE、bbolt 或日志。

FEAT-155受限草案只接纳精确产物与当前受管generation的原生input-only证据；创建/恢复和每次turn校验thread/cwd、无额外指令、无工具及权限。Host提示词不能充当权限边界，退出后缓存证据不再有效。原生内部历史及文本Provider通道与被禁用的任务文件/工具网络区分；真实Provider资格另验。见[草案资格](docs/scheduled-draft-input-only.md)。


### FEAT-155 3C-3B3B 本地候选

B3B原生候选部署描述只选择Store6和受管scope目录，必须先核对精确Runtime产物；不是权限开关。草案mapping只读回执的当前responder不得冒充历史发送来源。显式resume与turn序列化，冷历史缺失保留unknown。 真实Provider与产品D4没有因本批装配而获得资格。

4B显式本地验收的草案start/resume复用原固定计数Provider通道，request/stream retries均为0；计数服务不可用不退回直连。只继承Provider地址与重试配置，不继承普通权限验收的auto_review.policy。input-only、never、精确产物、工作目录、当前generation和每轮权限回执保持，Store6和公共wire不变。单批计数上限来自已批准验收预算，不是产品运行授权或完整Provider/D4通过结论。

固定输出schema同时作为受限线程的显式baseInstructions传给原生start/resume；这是结构化输出指引，不是任务文件/skills/MCP继承或权限证明。旧developer历史可能保持原文，因此不依赖修改该历史来更新指引。Provider返回仍须由Desktop对完整原生事实严格校验，不能以提示词替代schema或放宽input-only限制。

FEAT-155日常入口经Owner明确授权后复用原数据目录及Store6兼容迁移。普通图片能力与受限草案共用同一Runtime；全局dynamic-tool协商不构成草案工具权限，草案每轮仍须取得原生空工具、无继承和input-only证据。普通图片回调只接受原image turn绑定。启动选择不是计划执行grant，不放宽固定产物、有限授权、审批或零重发边界。

### FEAT-169 原生问答适配

问答与原生权限审批使用不同接口与状态。仅精确 interaction-tools candidate + local 开关启用；
回调绑定当前 generation、owned root、turn、item 和原 RPC。HTTP 保持本机 bearer；Desktop
仍验证自身 scope/session。回答只写回原通道，幂等回执不含答案，旧/结束请求不复活或重放。
有 autoResolutionMs 才可超时，首次交互暂停；超时仅空答复，不选推荐项、不批准操作。
敏感标记仅遮罩，原生模型输入/rollout 保持原语义；Host 不额外持久化/日志记录答案。


### FEAT-170 原生工具发现

Host仅生成受管普通聊天模型目录并通过原生thread/start/resume config选择；不新增搜索器、执行路由、凭据或审批状态。默认进程目录和辅助线程不开搜索，未资格MiniMax保持旧路径。ToolSearchEnabled只在匹配的local候选可开；关能力仍使用兼容reader并显式恢复基线目录。

选集准备复用既有ForTools隔离校验，修复旧入口误用memories关闭假设；当前选集、generation、thread/turn、参数和一次审批检查保持。真实产品Gateway拒绝测试确认发现不会代替批准。模型验收由独立FEAT-170最多12次Kimi计数器约束，实用5次且正常EOF退出；没有外部业务调用或数据迁移。

## FEAT-173 视频适配

复用现有独立 media bridge bearer、原生根轮次/专家 authority 和 Seedream 运营 Keychain 条目。仅新增封闭视频工具契约与 Host 私有最小任务索引；不持久化内容/URL/ACK，不向模型/前端传递凭据。精确固定 Ark 创建/查询端点；下载仅允许已审 TOS 主机、无重定向/代理/Ark Authorization。操作预占在 POST 前，停止后不重新创建，不自动 DELETE。完整实现边界、默认参数、交付与回退见 [视频适配](docs/feat173-video-generation.md)。
