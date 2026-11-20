// config.go 加载 JSON 配置 + 环境变量覆盖。
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"workbuddy2api/internal/auth"
	"workbuddy2api/internal/config"
	"workbuddy2api/internal/pool"
	"workbuddy2api/internal/prompt"
	"workbuddy2api/internal/server"
)

// APIKeyEntry 一条**分组密钥**（config 的 api_keys 元素）。
//
// 语义：请求以本 Key 鉴权时，只在与 Groups 有交集的账号中选号（账号侧标签见
// auth.Auth.Groups）。Groups 为空 = 不限分组（等价主密钥语义）。
type APIKeyEntry struct {
	Key    string   `json:"key"`
	Name   string   `json:"name"`
	Groups []string `json:"groups"`
	// Models 密钥级模型白名单（支持后缀 "*" 通配）；空 = 不限。不匹配本地 400，
	// 零上游请求（吸收自 hub）。
	Models []string `json:"models"`
	// Realm 密钥级域绑定（"cn" / "global"）；空 = 不限。请求路由到的 realm
	// 不匹配时本地 400。
	Realm string `json:"realm"`
	// Profiles 密钥级 profile 允许集（契约 §1 Selector）：空 = 不限；含 "*" = 任意。
	// 请求头 X-WB2A-Profile 的值必须在本集合内，否则 400 profile_not_allowed
	// （校验点在 Todo 22 的选号入口；本 todo 只负责字段与持久化）。
	Profiles []string `json:"profiles"`
}

// IdentityConfig 出站身份替换（反 11-128）：只作用于 system/assistant 的标准
// text block，绝不改 user 正文、tool 参数/结果、reasoning、图片与代码块。
// 默认关闭；Target 为空回落 WorkBuddy，Replacements 为 nil 时填默认映射。
type IdentityConfig struct {
	Enabled      bool              `json:"enabled"`
	Target       string            `json:"target"`
	Replacements map[string]string `json:"replacements"`
}

// Config 顶层配置。
type Config struct {
	Listen    string `json:"listen"`     // ":7863"
	APIKey    string `json:"api_key"`    // 空 = 不鉴权；主密钥，不限分组
	AuthDir   string `json:"auth_dir"`   // ./auths
	StateFile string `json:"state_file"` // ./data/state.json
	// Debug 完整请求诊断（默认关闭）。FullRequests 开启时记录入站/出站完整 JSON，
	// 写入 Dir/debug-YYYY-MM-DD.jsonl（已脱敏）。
	Debug struct {
		Enabled      bool   `json:"enabled"`
		FullRequests bool   `json:"full_requests"`
		Dir          string `json:"dir"`
	} `json:"debug"`
	// DNSServers 出站解析用的 DNS 服务器（空 = 系统解析器）；也可用 WB2A_DNS 覆盖。
	// Android/magisk 模块里没有 /etc/resolv.conf，必须显式指定，否则解析全落本机 :53。
	DNSServers []string `json:"dns_servers,omitempty"`

	// Proxies 账号级出口线路表：线路名 → 代理地址（http / https / socks5 / socks5h）。
	//
	// 面板会给账号绑一条线路（auths/*.json 顶层 `proxy` 写的是**线路名**），这个名字
	// 在这里解析成地址；线路名查不到时上游**明确报错、不静默直连**（静默直连等于
	// 「以为隔离了其实没隔离」，见 upstream.TransportFor）。
	Proxies map[string]string `json:"proxies"`

	// APIKeys 分组密钥表：每把密钥可绑定若干**业务分组**，请求命中该密钥时只在与
	// 这些分组有交集的账号中选号。
	//
	// 与 api_key 的关系：api_key 是**主密钥**、语义不变（等价 Groups 为空 = 不限分组，
	// 排在本表之前参与匹配）；api_keys 是**纯增量**——老部署不配这一段，行为与改动前
	// 逐字一致（JSON 未知字段对老二进制同样是忽略）。
	//
	// ⚠️ 本表的密钥**不得**写入 api_keys_legacy：那张表是给 nginx 做「旧 key 改写成
	// 当前 key」的别名表。一旦写进去，密钥在入口就被 nginx 改写成主密钥，分组身份当场
	// 丢失，表现为"分组密钥能拿到全部账号"——隔离静默失效，且从网关日志上完全看不出来。
	APIKeys []APIKeyEntry `json:"api_keys"`

	// Identity 出站身份替换配置（默认关闭，行为与迁移前逐字一致）。
	Identity IdentityConfig `json:"identity"`

	Server struct {
		// ReadTimeout 入站请求读取（含 body 上传）总时长上限（issue #100，吸收自 panel）。
		// http.Server 的 ReadTimeout 覆盖整个请求读取：大上下文/文件块请求经慢链路上传
		// 需要更宽裕的窗口；"0" = 不限制（旧 max_body_mb 的硬编码 60s 约束的接替）。
		ReadTimeout string `json:"read_timeout"` // "300s"；"0" = 不限制
		// MaxBodyMB 单请求体上限（MB，吸收自 hub）：默认 16；0 = 不限制。
		// 网关在读 body 前用 http.MaxBytesReader 拦截，超限 413（防并发大 body 打爆内存）。
		MaxBodyMB int `json:"max_body_mb"`
	} `json:"server"`

	// Logging 请求归档与调用来源（吸收自 panel；归档/来源默认开启，对齐 panel）。
	Logging struct {
		RequestArchiveEnabled bool `json:"request_archive_enabled"`
		RequestRetentionDays  int  `json:"request_retention_days"`
		RequestArchiveMaxMB   int  `json:"request_archive_max_mb"`
		RequestClientInfo     bool `json:"request_client_info"`
	} `json:"logging"`

	Cooldown struct {
		// hard_credit / err_threshold / err_cooldown 三个历史键已退役：
		// 硬冷却固定为次日 04:00（CooldownUntilTomorrow4AM），连续错误语义并入熔断器。
		// 旧 config 中的这些键因 JSON 未知字段而自然忽略，不报错。
		SoftRate string `json:"soft_rate"` // "600s"，软限流冷却基数
		// SoftRateMax 软冷却指数退避的封顶，默认 "2h"。
		// 空值回落默认，非法值报错（处理风格同 soft_rate）。
		SoftRateMax string `json:"soft_rate_max"` // "2h"
	} `json:"cooldown"`

	Schedule config.Schedule `json:"schedule"`

	// Admin 运维管理端点开关（issue #138/#118）。默认**关闭**：管理能力默认不暴露，
	// 避免「开了网关就等于开了账号管理面」。开启后
	// /admin/accounts/{uid}/{disable,enable,revive} 可用；鉴权与 /status 同源
	// （withAuth + 同一个 api_key，不另立管理密钥）。
	Admin struct {
		Enabled bool `json:"enabled"` // 默认 false
		// AuditEnabled 管理操作审计日志开关。默认**关闭**：审计会在磁盘上额外
		// 落一份文件，老部署即便开了 admin 也不该被动产生新文件，故与 enabled
		// 拆成两个开关。开启后 /admin 下每个动作（账号 disable/enable/revive、
		// 手动触发任务）追加一行 JSONL，含时间/动作/对象/结果/来源 IP 与
		// api_key 指纹（指纹而非原文）。
		// 要求 admin.enabled 同时开启——审计的对象就是这些端点，端点不存在时
		// 开着审计是个只会误导人的空配置，normalize 直接拒绝。
		AuditEnabled bool `json:"audit_enabled"` // 默认 false
		// AuditFile 审计日志路径。空 = 内置默认 ./data/admin_audit.log。
		// 与 state_file 同约定：父目录由进程自建（NewAuditLog 会 MkdirAll）。
		AuditFile string `json:"audit_file"`
	} `json:"admin"`

	// Metrics Prometheus 指标端点开关。默认**关闭**：开启后 GET /metrics 暴露
	// 进程内只读快照（账号池健康度 + 按模型的请求/延迟/token/积分），供 Prometheus
	// 抓取与 Grafana 看板。与 /status、/v1/stats 同走 withAuth（同一个 api_key，
	// 不另立指标密钥）；抓取端用 authorization/bearer_token 配置即可。
	// 数据源全是进程内状态，scrape 不产生任何上游请求。
	Metrics struct {
		Enabled bool `json:"enabled"` // 默认 false
	} `json:"metrics"`

	// Alerting 可用性阈值告警（webhook 推送）。默认**关闭**：关闭时不起 goroutine、
	// 不发任何 HTTP，行为与改动前逐字一致。目标 URL 由运维自备（自建接收端或
	// 企业微信/钉钉/Slack 的 incoming webhook）；网关从不因此调用上游。
	//
	// 阈值语义：min_healthy_* 是"最低可接受健康账号数"，**低于**该值才告警
	// （min=1 即"健康数为 0 时告警"）；**0 = 关闭该规则**——所以它是哨兵值而非
	// "未设置"，normalize 不会把 0 回落成默认（纯 CN 部署没有 global 账号，
	// min_healthy_global 默认 0 关闭，否则会常驻误报）。
	Alerting struct {
		Enabled             bool   `json:"enabled"`               // 默认 false
		WebhookURL          string `json:"webhook_url"`           // enabled 时必填，scheme 限 http/https
		Secret              string `json:"secret"`                // 非空则对 body 做 HMAC-SHA256 签名
		IntervalSeconds     int    `json:"interval_seconds"`      // 评估周期，默认 30
		TimeoutSeconds      int    `json:"timeout_seconds"`       // webhook 超时，默认 5
		StartupGraceSeconds int    `json:"startup_grace_seconds"` // 启动宽限（避开 auths 未 sync 的 0 健康态），默认 30
		MinHealthyCN        int    `json:"min_healthy_cn"`        // 默认 1；0 = 关闭该规则
		MinHealthyGlobal    int    `json:"min_healthy_global"`    // 默认 0 = 关闭（纯 CN 部署不误报）
		RecoverHealthy      int    `json:"recover_healthy"`       // 恢复阈值（迟滞上沿），默认 1
		BreakerThreshold    int    `json:"breaker_threshold"`     // 熔断账号数阈值，默认 0 = 关闭
		// MinConsecutiveFails 连续失败预警阈值：默认 3；0 = 关闭该规则。
		// 统计「连续失败计数 ≥ 该值」的账号数（熔断计数 fails 口径：401/403/429
		// 等喂入 +1，达 breaker_threshold 熔断），≥1 个即告警。与 breaker_high
		// 的区别：本规则在熔断边界同步发出，语义是「连续失败已达门槛」，而
		// breaker_high 只数已熔断账号。
		MinConsecutiveFails int  `json:"min_consecutive_fails"`
		ForTicks            int  `json:"for_ticks"`    // 连续满足多少拍才触发，默认 2
		ClearTicks          int  `json:"clear_ticks"`  // 连续不满足多少拍才解除，默认 2
		SendResolve         bool `json:"send_resolve"` // 恢复时是否也发通知，默认 false
	} `json:"alerting"`

	// Budget 当日积分预算闸（admission control）。默认**关闭**：
	// daily_credit_limit 为 0 表示不限，行为与改动前逐字一致。
	// 当日累计扣费达到上限后，网关直接拒掉后续对话请求（429 + 明确错误码），
	// 把积分损失截断在阈值附近——防的是跑飞的客户端、忘了关的脚本把积分烧光。
	Budget struct {
		// DailyCreditLimit 当日累计 credit 上限。**0 = 关闭该闸**（不限）——这是
		// 哨兵值而非"未设置"，normalize 不会把它回落成默认值；负值报错。
		// 计数按 CST 自然日重置（上游增长体系按 CST 刷新），进程重启即清零。
		// 只统计上游 usage 给出 credit 的请求，故当日用量是**下界**、真实日耗只会
		// 更多，阈值宜按保守值设（可先把闸当观察模式跑几天，看 /status 的
		// daily_budget.used 再定）。
		DailyCreditLimit float64 `json:"daily_credit_limit"`
	} `json:"budget"`

	Global struct {
		// Enabled global realm 路由开关。缺省 true：Realm() 正常把 realm=global/
		// domain=workbuddy.ai 的账号判为 global 并路由 global base/路径。
		// 显式 "enabled": false 关闭（逃生门，纯 CN 锁定：即便 auth 写了 realm=global
		// 也不路由，auth.Realm() 双保险的第一道闸）。纯 CN 部署行为不变：CN 账号
		// 恒判 cn，global base 只在 realm=global 的账号上被使用。
		Enabled bool `json:"enabled"`
		// ChatBase / BillingBase 国际版上游 base 覆盖；空 = 回落内置默认
		// https://www.workbuddy.ai（D5，internal/upstream.defaultGlobalBase）。
		ChatBase    string `json:"chat_base"`
		BillingBase string `json:"billing_base"`
	} `json:"global"`

	// Search 搜索工具端点开关（/v1/search）。默认**关闭**：关闭时路径不存在，
	// 与迁移前逐字一致（未注册的路由对探测与真 404 不可区分）。
	Search struct {
		Enabled bool `json:"enabled"` // 默认 false
	} `json:"search"`

	// MCP MCP 端点开关（/v1/mcp）。默认**关闭**，理由同 Search。
	MCP struct {
		Enabled bool `json:"enabled"` // 默认 false
	} `json:"mcp"`

	// Profiles 产品 profile（cn-cli / cn-work / intl-cli / intl-work）的路由开关。
	//
	// 契约 §1 / §5：**默认全关** —— 迁移前行为逐字一致。两个键分工：
	//   · Enabled=false → 完全走旧的 chatBase(a)/globalOn(a)，profile 只是被写进
	//     auth 文件（detect_only 或纯观测）；
	//   · DetectOnly=true → 只计算并落盘 profile，**URL 路由与选号过滤都不使用它**。
	//     只有 Enabled=true 且 DetectOnly=false 才真正按 profile 路由。
	//
	// **restart-only**：接线在启动期（Todo 21 的 productprofile 表与 base 解析），
	// 不进 livecfg.Snapshot —— 热更会让「面板说已保存、实际路由没变」。两个键都
	// 在 restartRequiredPaths 里，保存后如实提示重启。
	Profiles struct {
		Enabled    bool `json:"enabled"`     // 默认 false
		DetectOnly bool `json:"detect_only"` // 默认 true
	} `json:"profiles"`

	// Auth 账号凭证文件的落盘行为。
	//
	// FileMode 只作用于 **新建** auth 文件（已有文件的权限在 SaveAtomic 里以磁盘
	// 现状为准）。空 = 保持现状 0600；允许 0600 / 0640 / 0644 —— 跨 uid 部署
	// （manager 写入、core 读取）需要组读。**restart-only**：不进 livecfg.Snapshot，
	// 面板保存只落盘，改值需重启进程才生效（见 applyAuthFileMode）。
	Auth struct {
		FileMode string `json:"file_mode"` // ""（=0600）/ "0600" / "0640" / "0644"
		// DeleteOnAuthFailure 授权失效时是否删除凭据文件（默认 false = 只禁用保留）。
		// 开启后删除前仍会做只读可用性探测，不确定则保留。
		DeleteOnAuthFailure bool `json:"delete_on_auth_failure"`
	} `json:"auth"`

	Upstream struct {
		// TimeoutSeconds 短 RPC（refresh/checkin/balance/FetchModels）总时长上限，默认 120。
		TimeoutSeconds int `json:"timeout_seconds"`
		// HeaderTimeoutSeconds 聊天 SSE 首字节前（响应头）上限；<=0 回落 TimeoutSeconds。
		HeaderTimeoutSeconds int `json:"header_timeout_seconds"`
		// IdleTimeoutSeconds 聊天 SSE 流中空闲上限（活跃吐数据续命不掐）；<=0 回落默认 300。
		IdleTimeoutSeconds int `json:"idle_timeout_seconds"`
		// UserAgent 出站 User-Agent 显式覆盖（非空时全路径生效，优先于默认三段式）。
		// 全部出站请求生效：chat/refresh/checkin/balance/report/travel/FetchModels。
		// issue #42 深挖：官网「使用端」列基于出站请求 UA 的服务端归因，官方 WorkBuddy
		// 桌面 UA 为 `WorkBuddy/<version>`。默认值已对齐官方（A 段变更），用户仍可配完全
		// 自定义值改写。
		UserAgent string `json:"user_agent"`
		// ClientVersion WorkBuddy 客户端版本段（出站 UA 的 `WorkBuddy/<ver>` 与白名单
		// 头组 X-IDE-Version 的取值）。空 = 内置默认（对齐官方 5.5.4 分发包）；
		// 显式配置（如升级后的桌面包版本）则随配置走。
		ClientVersion string `json:"client_version"`
		// CliVersion 出站 UA 中 `CLI/<ver>` 段的版本。空 = 内置默认（对齐官方内置 CLI
		// 2.137.1）；显式配置则随配置走。
		CliVersion string `json:"cli_version"`

		// DeviceToken 设备风控 Token（X-Device-Token 头）全局兜底。
		// 容器内无桌面端 Turing SDK，这是把外部生成的 token 注入的入口；空 = 不注入。
		// 每号覆盖优先级：auths 文件 device_token > 本全局值 > DeviceTokenFile（文件兜底）。
		DeviceToken string `json:"device_token"`
		// DeviceTokenFile 宿主落盘的 device token 文件路径（可选，空 = 不读文件）。
		// 读取频率限 5 分钟一次缓存，>1KB 或读失败则忽略（优雅降级不注入）。
		DeviceTokenFile string `json:"device_token_file"`
		// ClientName 用量归属头 X-Product/X-IDE-Name/X-IDE-Type 的取值。
		// 空（缺省）= "WorkBuddy"：伪造官方桌面端指纹（X-IDE-* 四头 + X-Agent-Purpose，
		// 上游用量归因不再出现 client/agentPurpose 为空的网关特征）。
		// 显式配 "SaaS" 还原旧行为（仅 X-Product="SaaS"，不设 X-IDE-*）。
		ClientName string `json:"client_name"`
		// PassthroughIP 是否透传客户端 IP（X-Forwarded-For/X-Real-IP 首段）给上游。
		// 缺省 false（反代安全边界：不把内网/代理 IP 暴露给上游）；true 才透传。
		PassthroughIP bool `json:"passthrough_ip"`
		// GzipBody chat 请求体超过阈值时用 gzip 压缩后再发上游（issue #297）。
		// 缺省 false（保守：短请求零开销，排障时也不会多一层编码）；true 才压缩。
		GzipBody bool `json:"gzip_body"`
		// CABundle 额外根证书 PEM 文件路径（企业代理/Clash TLS 解密场景）：在系统
		// 根证书之外追加，不关闭证书校验。空 = 不加载。
		CABundle string `json:"ca_bundle"`
		// CNChatBase 国内版对话上游覆盖（如 https://www.workbuddy.cn）；空 = 内置
		// 默认 https://copilot.tencent.com。仅改「往哪发」，计费侧不变。
		CNChatBase string `json:"cn_chat_base"`
		// ModelAliases 模型别名/重定向（吸收自 hub 的后台模型重定向）：键为源模型名
		// （支持后缀 "*" 通配），值为目标模型名；命中后改写请求 model，选号/账本按
		// 目标模型记账。默认空 = 不启用（避免静默改写用户请求）。
		ModelAliases map[string]string `json:"model_aliases"`
		// RetryEnabled 聊天 SSE 请求的**同账号瞬时重试**开关。默认关闭：
		// 打开后仅对 5xx 与传输层失败按 retry_attempts 次重试（同一账号、
		// 指数退避），429/402/401/403 等**永不重试**（配额/凭据问题重试只会更糟）。
		// 关闭 = 行为与现状逐字一致（5xx/传输失败直接走换号轮转）。
		RetryEnabled bool `json:"retry_enabled"`
		// RetryAttempts 同账号最多重试次数（第 1 次失败后额外重试次数），钳 [1,5]。
		// 默认 1：一次瞬时 5xx/连接失败最多多打一遍上游。上限 5 对齐
		// workbuddy-switch-plus mirror.py 的 MAX_ATTEMPTS_CAP。
		RetryAttempts int `json:"retry_attempts"`
		// RetryBackoff 重试退避基数（秒），钳 [0.25,8]。第 n 次重试等待
		// base·2^n 秒封顶 8s（对齐 mirror MAX_BACKOFF_CAP），并施加 ±25% 抖动。
		RetryBackoff float64 `json:"retry_backoff"`
		// MaxImages 单请求允许的图片数上限。**0 = 不限**（默认，与迁移前逐字一致）。
		// 超过上限时的处置由 ImagePolicy 决定；本字段只描述阈值，不改变请求内容。
		MaxImages int `json:"max_images"`
		// ImagePolicy 图片数超过 MaxImages 时的处置策略，默认 passthrough（透传，
		// 与迁移前逐字一致）。truncate = 截断到上限；error = 本地拒绝并回 400。
		// 非法值在启动期报错（normalize），不静默回落——静默回落会让运维以为策略
		// 生效了，实际仍在透传。
		ImagePolicy string `json:"image_policy"`
		// CapabilityGuard 能力预检开关。默认 false：不向上游预检模型能力，
		// 请求原样转发（与迁移前逐字一致）。开启后由后续 todo 的预检实现消费。
		CapabilityGuard bool `json:"capability_guard"`
		// RequestProfile 出站请求兼容 profile：legacy（默认，逐字透传）/ official
		// （桌面头 + gzip + body 默认值，仅 CN 站生效）。热更只影响后续请求。
		RequestProfile string `json:"request_profile"`
		// StreamKeepaliveSeconds 首字节前 SSE 注释心跳周期（秒）。默认 15；0 关闭；
		// 负数在 normalize 报错（无合理语义，且不能静默当成关闭）。
		StreamKeepaliveSeconds int `json:"stream_keepalive_seconds"`
		// FirstByteRetry 首字节前传输层失败时同账号重开一次。nil（未配置）= 默认
		// 开启；显式 false 关闭。用指针是为了区分「没写」与「写了 false」。
		FirstByteRetry *bool `json:"first_byte_retry"`
		// HeadOrder 出站请求头按官方真机顺序发送（conn 层重排）。默认 false：
		// 顺序对齐属于指纹级变更，先灰度验证再开。开启后新连接生效；已池化连接
		// 保持原状（重启或连接自然回收后全部生效）。
		HeadOrder bool `json:"head_order"`
		// TLSFingerprint 出站 ClientHello 指纹档位："node" 复刻官方 Node/OpenSSL
		// （JA3+JA4 双对齐）；"go"（默认/空）保持 crypto/tls 原生形态。
		// 指纹级变更，先灰度验证再开；运行期可切，回滚改配置即可。
		TLSFingerprint string `json:"tls_fingerprint"`
	} `json:"upstream"`

	Features struct {
		// SanitizeBlacklistFingerprints 出站请求体黑名单指纹脱敏（默认 true；false 完全还原）。
		SanitizeBlacklistFingerprints bool `json:"sanitize_blacklist_fingerprints"`
		// EmbeddingsEnabled 实验性 /v1/embeddings 端点开关（默认 false；关闭时端点回
		// 403 embeddings_disabled）。面板保存后经 livecfg 热生效。
		EmbeddingsEnabled bool `json:"embeddings_enabled"`
	} `json:"features"`

	// Thinking 网关思考档位策略（issue #18/#21）：enabled=false 时不碰档位，
	// 行为退回只有 injectThinking + 降级的旧管线。client_priority=true 时客户端
	// 发了档位就按客户端（含 off），只在缺档时补默认；false 时网关优先改写。
	// override_scope=level 只覆盖档位、尊重客户端主动关闭；all 连关闭也覆盖。
	// default_effort 可为具体档位或 "max"（取模型支持的最高档）；model_defaults
	// 支持 "realm:model" 精确键与裸名两域共用。保存后热生效。
	Thinking struct {
		Enabled        bool              `json:"enabled"`
		DefaultEffort  string            `json:"default_effort"`
		ClientPriority bool              `json:"client_priority"`
		OverrideScope  string            `json:"override_scope"`
		ModelDefaults  map[string]string `json:"model_defaults"`
	} `json:"thinking"`

	Models struct {
		// Hidden 不对外暴露的模型黑名单。裸名=两域都藏；"cn:xxx"/"global:xxx"=只藏该域。
		// 生效点：GET /v1/models 列表过滤 + POST /v1/chat/completions 点名拒绝。
		// 面板保存后经 livecfg 热生效，无需重启。
		Hidden []string `json:"hidden"`
		// Allowed 对外暴露的模型白名单（issue #68）。条目语法与 Hidden 一致：
		// 裸名=两域都允许；"cn:xxx"/"global:xxx"=只允许该域。空数组/未配置 =
		// 白名单不启用（默认放行全部，向后兼容）。非空时仅白名单内模型可出现在
		// /v1/models 并被点名调用，白名单外一律 400 拒绝（不打上游）。生效点在
		// 别名映射之后（别名解析出的真实目标同样受检，不能绕过白名单）；与 Hidden
		// 共存时取交集语义：Allowed 圈定「可能可见」集合，Hidden 仍可从中再剔除。
		// 面板保存后经 livecfg 热生效，无需重启。
		Allowed []string `json:"allowed"`
	} `json:"models"`

	Prompt struct {
		// Mode passthrough（默认）= 透传客户端原始 system（降级重试仍会切到 Degraded）；
		// custom = 网关用自有系统提示词替换客户端 system/developer（显式配置仍可覆盖回替换）；
		// append = 两者并用：开头连续 system/developer 块后插网关 system，既有消息逐字不动（issue #129）。
		Mode string `json:"mode"` // "custom" / "append" / "passthrough"
		// File 提示词文件路径；空 = 内置默认 defaultprompt.md；
		// 路径非空但不可读 → 启动报错（fail fast，避免静默回落到内置默认）。
		File string `json:"file"`
	} `json:"prompt"`

	// PromptText 解析后的系统提示词文本（custom/append 模式使用）。
	PromptText string `json:"-"`

	Upstash struct {
		URL   string `json:"url"`   // 空 = 纯内存模式；支持完整 rediss:// URL 或 https://xxx.upstash.io host
		Token string `json:"token"` // url 非完整连接串时用于组装 rediss://default:<token>@<host>:6379
	} `json:"upstash"`

	Pool struct {
		Strategy           pool.RegionStrategies   `json:"strategy"`
		AccountOrder       pool.RegionAccountOrder `json:"account_order,omitempty"`
		MaxInFlight        int                     `json:"max_in_flight"`        // 单账号最大在途请求数，0 = 不限
		MaxInFlightGlobal  int                     `json:"max_in_flight_global"` // global 域单账号在途上限（WAF 403 风控分档），0 = 回落 max_in_flight
		BreakerThreshold   int                     `json:"breaker_threshold"`    // 连续失败次数触发熔断，默认 3
		BreakerCooldown    string                  `json:"breaker_cooldown"`     // 基础熔断时长，默认 "30m"
		BreakerCooldownMax string                  `json:"breaker_cooldown_max"` // 指数退避封顶，默认 "6h"
		// 连败降权（issue #114「累计错误率高/连续失败 N 次的账号移出候选池一段时间」）：
		// ErrClient/传输层这类「不罚号」失败连续计数，达阈临时出池。与冷却/熔断
		// 并存取更长者不叠加。默认 5 次 / 10m。
		DegradeThreshold   int     `json:"degrade_threshold"`    // 连败次数触发降权，默认 5
		DegradeCooldown    string  `json:"degrade_cooldown"`     // 降权时长（固定，非指数退避），默认 "10m"
		DegradeCooldownMax string  `json:"degrade_cooldown_max"` // 降权时长的上限钳制，默认 "2h"（仅当 cooldown 超该值才钳制）
		IdleWeightPerHour  float64 `json:"idle_weight_per_hour"` // 闲置补偿：每小时未用 +0.5 权重
		IdleWeightMax      float64 `json:"idle_weight_max"`      // 闲置补偿封顶，默认 5.0
		// ExpiringSoon 快过期积分窗口（如 "168h"=7天）：签到查余额时，到期时间在此窗口内
		// 的积分被标记为"快过期"，选号优先消耗（issue:积分过期）。空/0 = 禁用分桶。
		ExpiringSoon string `json:"expiring_soon"`
		// PreferExpiring 最早到期优先路由开关（panel prefer_expiring，默认 true）：
		// 开启时账号的"快过期积分占比"参与选号权重加成；false = 关闭加成（普通权重）。
		PreferExpiring bool `json:"prefer_expiring"`
		// CreditExhausted 积分耗尽后的冷却时长（如 "10m"）。空 = 旧行为：硬冷却到次日 04:00
		// （等签到恢复）。配了就只退出这一小段，到期回到候选池（issue #78）。
		CreditExhausted string `json:"credit_exhausted"`
		// CostExploreInterval costTier 条件探索窗口（issue #136 方案 a′）：tier 0
		// 垄断层存在且 tier 1 有成员时，距上次探索 ≥ 窗口则本次 pick 生效层切
		// tier 1-only（探索=搭车改道，零新增上游请求；成功即毕业，失败走既有
		// 错误策略）。默认 "30m"（≤48 次/天/模型）；"0" 关停（完全回到现状行为）；
		// 空值回落默认。
		CostExploreInterval string `json:"cost_explore_interval"`
		// BalanceWindow 窗口用量调度窗口（issue #112）：按 (账号, 模型) 本窗口 token
		// 用量反比降权，打散热点号。默认 "1h"；"0" 关停（行为与旧版逐字节一致）。
		BalanceWindow string `json:"balance_window"`
		// WeightDefault 账号级选号权重默认值（weight 乘子）：默认 1.0（等价现行
		// 纯三因子权重，行为逐字一致）。auth 文件显式 weight 的账号用其配置值；
		// 0 = 只读备用（不参与自动轮转）。钳 (0,1000]。
		WeightDefault float64 `json:"weight_default"`
		// MaxConcurrencyDefault 账号级并发上限默认值：默认 0 = 不限（回落现行
		// max_in_flight / max_in_flight_global 分档，行为逐字一致）。auth 文件
		// 显式 max_concurrency 的账号用其配置值。钳 [0,256]。
		MaxConcurrencyDefault int `json:"max_concurrency_default"`
		// MinIntervalDefault 账号级最小请求间隔默认值（秒）：默认 0 = 不限
		// （行为逐字一致）。auth 文件显式 min_interval 的账号用其配置值。
		// 软约束：全部被限住时回落 LRU 兜底，不报「暂无可用账号」。钳 [0,3600]。
		MinIntervalDefault float64 `json:"min_interval_default"`
		// MaxTotalConcurrency 全池总并发上限：默认 0 = 不限（行为逐字一致）。
		// 顶满时本次选号返回 nil → handler 回 503（比 mirror 的忙等让渡更稳，
		// 不进热路径忙等）。钳 [0,512]。
		MaxTotalConcurrency int `json:"max_total_concurrency"`
		// AcquireTimeout 满额时等待在途名额的最长时间；"0" = 不等待（旧行为，直接 503）。
		AcquireTimeout string `json:"acquire_timeout"`
		// MaxQueueDepth 等待队列上限；0 = 不限（不推荐）。
		MaxQueueDepth int `json:"max_queue_depth"`
		// CreditFloor 积分保底：账号余额低于该值时，对实测收费模型不再参与选号
		// （防止收费请求把余额打穿、连免费模型都冷却到次日签到）。0 = 关闭（默认）。
		CreditFloor int64 `json:"credit_floor"`
		// AccountDailyCreditLimit 单账号当日 credit 上限（0 = 关闭）：达到上限的账号
		// 当日不再参与选号（吸收自 hub 的账号限额护栏）。
		AccountDailyCreditLimit float64 `json:"account_daily_credit_limit"`
		// AccountDailyTokenLimit 单账号当日 prompt token 上限（0 = 关闭）：达到上限
		// 的账号当日不再参与选号。与 credit 闸互补——免费/近乎不扣费的模型
		// （如 hy4free）绕过 credit 闸猛灌上下文，只能靠输入量兜底。
		AccountDailyTokenLimit int64 `json:"account_daily_token_limit"`
		// LargePromptThreshold 超大 prompt 阈值（token，0 = 关闭该保护）：超过它的
		// 请求撞 429 时**不换号重放**，改为等该号冷却后同号重试一轮，仍失败回 429。
		// 动机：一条 900k 上下文按 MaxRotate 重放到多个账号，是最强的多账号关联特征。
		LargePromptThreshold int64 `json:"large_prompt_threshold"`
		// LargePromptMaxWait 大 prompt 撞限流后等待同号冷却的上限（"0" = 不等待，
		// 直接回 429）。等待期间持有该号在途名额，故不宜过大。
		LargePromptMaxWait string `json:"large_prompt_max_wait"`
		// AccountFaultHold 11140 账号级风控处置：长冷却时长（默认 "24h"）；
		// "0" = 立即永久禁用（旧行为）。
		AccountFaultHold string `json:"account_fault_hold"`
		// AccountFaultDisableAfter 连续 N 次 11140 后升级永久禁用（默认 3；<=0 = 不升级）。
		AccountFaultDisableAfter int `json:"account_fault_disable_after"`
		// CrossDomainFallback 裸模型名跨域回退开关（issue #135），默认 false（零回归）。
		CrossDomainFallback bool `json:"cross_domain_fallback"`
		// ModelFallback 模型降级路由表：key = 客户端请求的模型（裸名或 "cn:x"/"global:x"
		// 前缀键），value = 该模型被 6004 模型级限流时改用的等价模型。
		// 例：{"deepseek-v4.1-flash": "deepseek-v4-flash"}。
		//
		// 语义：等价模型是同一底层能力、只是计价不同；便宜的那个被限流时改用稍贵的
		// 继续服务（可用性优先），限流解除后自动回原模型（不写任何持久状态）。
		// 只对 6004 生效；11102/11101/普通 429/5xx 都不降级。
		// 缺省 nil = 不降级（对老配置零影响）；面板保存后经 livecfg 热生效。
		ModelFallback map[string]string `json:"model_fallback"`
	} `json:"pool"`

	// Panel 管理面板鉴权（吸收自 hub 的独立面板密码）：password_hash 非空时启用
	// 密码登录（浏览器会话 cookie），API Key（Bearer）仍然有效；空 = 仅 Bearer（旧行为）。
	Panel struct {
		PasswordHash string `json:"password_hash"` // PBKDF2 摘要（wb2api -hash-password 生成）
		SessionHours int    `json:"session_hours"` // 会话有效期小时数（默认 24）
	} `json:"panel"`

	SessionSticky struct {
		Enabled    bool   `json:"enabled"`     // 默认 true
		TTL        string `json:"ttl"`         // 会话绑定 TTL，默认 "30m"
		GCInterval string `json:"gc_interval"` // 会话 GC 周期，默认 "5m"
	} `json:"session_sticky"`

	// 解析后
	// AuthFileMode 解析后的 auth.file_mode；仅 AuthFileModeSet 为 true 时有效
	// （空串 = 未配置 = 保持现状 0600）。restart-only：只在启动期经
	// applyAuthFileMode 接到 auth.SetFileMode，normalize 只校验不接线。
	AuthFileMode        os.FileMode   `json:"-"`
	AuthFileModeSet     bool          `json:"-"`
	SoftRateDur         time.Duration `json:"-"`
	SoftRateMaxDur      time.Duration `json:"-"`
	BreakerCooldownDur  time.Duration `json:"-"`
	BreakerCooldownMaxD time.Duration `json:"-"`
	DegradeCooldownDur  time.Duration `json:"-"`
	DegradeCooldownMaxD time.Duration `json:"-"`
	SessionTTL          time.Duration `json:"-"`
	SessionGCInterval   time.Duration `json:"-"`
	TaskSweepInterval   time.Duration `json:"-"` // 0 = 不启动（task_sweep_enabled=false）
	ExpiringSoonDur     time.Duration `json:"-"`
	// ServerReadTimeoutDur 解析后的入站请求读取上限（issue #100，吸收自 panel）；
	// 0 = 不限制。
	ServerReadTimeoutDur time.Duration `json:"-"`
	// AccountFaultHoldDur 解析后的 11140 长冷却时长（0 = 立即禁用）。
	AccountFaultHoldDur time.Duration `json:"-"`
	// LargePromptMaxWaitDur 解析后的「大 prompt 撞限流后等待同号冷却」上限。
	LargePromptMaxWaitDur time.Duration `json:"-"`
	// CreditExhaustedDur 解析后的积分耗尽冷却时长（issue #78）；0 = 不启用
	// （保持「硬冷却到次日 04:00」的旧行为）。
	CreditExhaustedDur time.Duration `json:"-"`
	// CostExploreIntervalDur 解析后的 costTier 探索窗口（issue #136）；0 = 关停。
	CostExploreIntervalDur time.Duration `json:"-"`
	// BalanceWindowDur 解析后的窗口用量调度窗口（issue #112）；0 = 关停。
	BalanceWindowDur time.Duration `json:"-"`
	// AcquireTimeoutDur 解析后的满额等待上限；0 = 不等待。
	AcquireTimeoutDur time.Duration `json:"-"`
}

// DefaultIdentity 返回 identity 段的默认值：默认关闭，目标 WorkBuddy，
// 常见客户端身份词全部替换为 WorkBuddy。每次调用返回独立 map，避免共享可变状态。
func DefaultIdentity() IdentityConfig {
	return IdentityConfig{
		Enabled: false,
		Target:  "WorkBuddy",
		Replacements: map[string]string{
			"Claude Code":      "WorkBuddy",
			"Claude":           "WorkBuddy",
			"DeepSeek Harness": "WorkBuddy",
			"Codex":            "WorkBuddy",
			"ZCode":            "WorkBuddy",
			// 渠道兼容短语（上游 v1.14.40/41）：DSH system 中这两句会触发国内站
			// 400/11-128；等义改写后同一报文可通过。只在 identity.enabled 时生效。
			"workspace root":     "workspace base",
			"are paths the user": "are paths that the user",
		},
	}
}

// Default 默认配置。
func Default() *Config {
	c := &Config{
		Listen:    ":7863",
		APIKey:    "",
		AuthDir:   "./auths",
		StateFile: "./data/state.json",
	}
	// identity 默认关闭 + 目标 WorkBuddy；request_profile 默认 legacy（零回归）。
	c.Identity = DefaultIdentity()
	c.Upstream.RequestProfile = "legacy"
	c.Cooldown.SoftRate = "600s"
	c.Cooldown.SoftRateMax = "2h"
	// 排程段默认值由 internal/config 集中维护（cmd/server 与 cmd/activity 共用，
	// 消除 issue #49 的默认值漂移）。
	c.Schedule = config.DefaultSchedule()
	c.Upstream.TimeoutSeconds = 120
	// HeaderTimeoutSeconds/IdleTimeoutSeconds 默认 0（未设置态），回落见 normalize()。
	c.Upstream.HeaderTimeoutSeconds = 0
	c.Upstream.IdleTimeoutSeconds = 0
	// Global.Enabled 缺省 true（纯 CN 行为不变：CN 账号恒判 cn，global base 不被使用）；
	// ChatBase/BillingBase 缺省空（回落内置默认）。
	c.Global.Enabled = true
	// 出站指纹默认伪造官方 WorkBuddy 桌面端：UA 三段式 + X-IDE-* 头组
	// （upstream.Client 的 attributionClientName 空值也回落 WorkBuddy，双保险）；
	// 显式 client_name="SaaS" 还原旧行为。
	c.Upstream.ClientName = "WorkBuddy"
	c.Features.SanitizeBlacklistFingerprints = true
	c.Prompt.Mode = "passthrough" // 缺省 passthrough：默认透传客户端原始 system；显式配置 custom 仍可覆盖回替换
	c.Pool.MaxInFlight = 3
	// MaxInFlightGlobal 缺省 2：global 域 WAF 风控更紧，压低单号并发（WAF 403
	// 修复 P1-1）；0/负数 normalize 回落。显式 0 需配 -1 之外的方式关闭分档
	// ——这里约定 0 = 未设置回落默认 2（与 max_in_flight 的 0=不限语义不同，
	// 分档键的 0 没有合理语义，回退分档默认最稳）。
	c.Pool.MaxInFlightGlobal = 2
	c.Pool.BreakerThreshold = 3
	c.Pool.BreakerCooldown = "30m"
	c.Pool.BreakerCooldownMax = "6h"
	c.Pool.DegradeThreshold = 5
	c.Pool.DegradeCooldown = "10m"
	c.Pool.DegradeCooldownMax = "2h"
	c.Pool.IdleWeightPerHour = 0.5
	c.Pool.IdleWeightMax = 5.0
	c.Pool.ExpiringSoon = "168h" // 快过期窗口默认 7 天：官方活动奖励积分多在两周内过期
	c.Pool.PreferExpiring = true // 缺省开启：奖励积分优先在过期前消耗
	// costTier 探索默认 30m（issue #136：垄断破除 + 搭车改道零新增请求）；"0" 关停。
	c.Pool.CostExploreInterval = "30m"
	// 超大 prompt 保护缺省开启（200k tokens）：超过它的请求撞限流时不再换号重放。
	// 这是 2026-11-07 批量封禁（11140 unusual activity）的针对性护栏，缺省值取
	// 事故现场「问题请求」的下沿——实测触发封禁的请求绝大多数 ≥500k。
	c.Pool.LargePromptThreshold = 200000
	c.SessionSticky.Enabled = true
	c.SessionSticky.TTL = "30m"
	c.SessionSticky.GCInterval = "5m"
	// Metrics.Enabled / Admin.Enabled 缺省 false（零值）：管理面与指标面都不默认暴露，
	// 老 config 不含这两个键时行为逐字不变。这里显式写出以明示默认值意图。
	c.Metrics.Enabled = false
	// 审计同样缺省关闭；路径给默认值（与 state_file 同目录约定）——开关关着时
	// 该路径是惰性的，写出来只是让 config.example.json 的取值与实现一致。
	c.Admin.AuditEnabled = false
	c.Admin.AuditFile = "./data/admin_audit.log"
	// 预算闸缺省关闭：daily_credit_limit 的 0 是"不限"哨兵，**故意不回落默认值**
	// （与 alerting.min_healthy_global 同风格）。这里显式写出以明示这一意图。
	c.Budget.DailyCreditLimit = 0
	// Alerting 缺省关闭；各阈值/周期给默认值，但 min_healthy_global 与
	// breaker_threshold 的 0 是"关闭该规则"的哨兵，不能改（见 Config.Alerting 注释）。
	c.Alerting.IntervalSeconds = 30
	c.Alerting.TimeoutSeconds = 5
	c.Alerting.StartupGraceSeconds = 30
	c.Alerting.MinHealthyCN = 1
	c.Alerting.MinHealthyGlobal = 0
	c.Alerting.RecoverHealthy = 1
	c.Alerting.BreakerThreshold = 0
	c.Alerting.ForTicks = 2
	c.Alerting.ClearTicks = 2
	// 同号瞬时重试默认关闭：行为与现状逐字一致（字段存疑不影响启动）。
	// RetryAttempts=1（最多重试 1 次）/ RetryBackoff=0.5s 是开启后的保守默认。
	c.Upstream.RetryEnabled = false
	c.Upstream.RetryAttempts = 1
	c.Upstream.RetryBackoff = 0.5
	// 流式韧性默认：首字节前 15s 注释心跳 + 首字节失败重放一次（零回归由
	// 关闭两项实现：stream_keepalive_seconds=0 / first_byte_retry=false）。
	c.Upstream.StreamKeepaliveSeconds = 15
	c.Upstream.FirstByteRetry = boolPtr(true)
	// 完整请求诊断默认关闭；目录缺省 ./data。
	c.Debug.Dir = "./data"
	// 账号级流量整形默认 = 无此功能（weight=1.0 等价纯三因子；限额 0 = 不限）。
	c.Pool.WeightDefault = 1.0
	c.Pool.MaxConcurrencyDefault = 0
	c.Pool.MinIntervalDefault = 0
	c.Pool.MaxTotalConcurrency = 0
	c.Pool.AcquireTimeout = "30s"
	c.Pool.MaxQueueDepth = 64
	c.Pool.CreditFloor = 0
	// 连续失败预警默认开启（阈值 3，镜像 mirror 的 account_fail_threshold=3）；
	// 0 显式关闭。
	c.Alerting.MinConsecutiveFails = 3
	// 请求归档与调用来源默认开启（对齐 panel）；保留策略默认 7 天 / 100MB。
	c.Logging.RequestArchiveEnabled = true
	c.Logging.RequestClientInfo = true
	c.Logging.RequestRetentionDays = 7
	c.Logging.RequestArchiveMaxMB = 100
	// 入站读取上限默认 300s（吸收自 panel issue #100；"0" = 不限制）。
	c.Server.ReadTimeout = "300s"
	// 请求体上限默认 16MB（吸收自 hub）；0 = 不限制。
	c.Server.MaxBodyMB = 16
	// 面板会话有效期默认 24h（密码登录启用时才生效）。
	c.Panel.SessionHours = 24
	// 11140 处置默认：24h 长冷却 + 连续 3 次升级禁用（旧行为可配 "0" 立即禁用）。
	c.Pool.AccountFaultHold = "24h"
	c.Pool.AccountFaultDisableAfter = 3
	// 图片/能力门禁与工具端点默认**全关**（零值），行为与迁移前逐字一致。
	// 这里显式写出以明示默认值意图（config.example.json 与此一致）。
	c.Upstream.MaxImages = 0
	c.Upstream.ImagePolicy = "passthrough"
	c.Upstream.CapabilityGuard = false
	c.Search.Enabled = false
	c.MCP.Enabled = false
	// 产品 profile 路由默认**关闭 + 仅检测**：迁移前行为逐字一致（契约 §5）。
	c.Profiles.Enabled = false
	c.Profiles.DetectOnly = true
	// auth.file_mode 默认空 = 保持现状 0600（不设进程级覆盖）。
	c.Auth.FileMode = ""
	return c
}

// boolPtr 返回 v 的指针（配置里可区分「未配置」与「显式 false」）。
func boolPtr(v bool) *bool { return &v }

// firstByteRetryEnabled 返回 first_byte_retry 的生效值：nil = 未配置 → true。
func (c *Config) firstByteRetryEnabled() bool {
	return c.Upstream.FirstByteRetry == nil || *c.Upstream.FirstByteRetry
}

// Load 从文件读，再用 WB2A_* env 覆盖。
func Load(path string) (*Config, error) {
	c := Default()
	if path != "" {
		if st, statErr := os.Stat(path); statErr == nil && st.IsDir() {
			return nil, fmt.Errorf("config %s 是目录而非文件——Docker 部署缺 config.json 时 bind mount 会创建同名目录；请先 cp config.example.json config.json，或删除该目录（程序会自动生成配置）", path)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read config: %w", err)
		}
		if err := json.Unmarshal(raw, c); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
	}
	applyEnv(c)
	if err := c.normalize(); err != nil {
		return nil, err
	}
	return c, nil
}

// WriteDefault 在 path 不存在时生成一份新配置（随机 api_key + 监听 127.0.0.1:7863），
// 以 0600 权限独占创建，并返回生成的 api_key；文件已存在则报错、不覆盖。
func WriteDefault(path string) (string, error) {
	raw := make([]byte, 18)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("gen api_key: %w", err)
	}
	key := "sk-" + base64.RawURLEncoding.EncodeToString(raw)

	c := Default()
	c.APIKey = key
	c.Listen = "127.0.0.1:7863"
	if err := c.normalize(); err != nil {
		return "", err
	}
	out, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal config: %w", err)
	}

	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", fmt.Errorf("mkdir config dir: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("write config: %w", err)
	}
	if _, err := f.Write(out); err != nil {
		f.Close()
		return "", fmt.Errorf("write config: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("write config: %w", err)
	}
	return key, nil
}

var writeDefault = WriteDefault

// LoadOrCreate 先尝试读取 path，仅当文件不存在时生成默认配置。
// 生成失败但文件此时已可读（并发首启竞争 / EEXIST）时重试 Load，返回该配置与空 key；
// 否则记录日志并回落 defaults+env。
func LoadOrCreate(path string) (*Config, string, error) {
	cfg, err := Load(path)
	if err == nil {
		return cfg, "", nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, "", err
	}

	key, werr := writeDefault(path)
	if werr != nil {
		// 竞争失败方的 writeDefault 会因 O_EXCL / EEXIST 报错，但文件此时已由胜者写好。
		if cfg, lerr := Load(path); lerr == nil {
			return cfg, "", nil
		}
		log.Printf("config %s not found and could not be generated: %v; using defaults+env", path, werr)
		cfg, err = Load("")
		return cfg, "", err
	}
	cfg, err = Load(path)
	return cfg, key, err
}

func applyEnv(c *Config) {
	if v := os.Getenv("WB2A_LISTEN"); v != "" {
		c.Listen = v
	}
	if v := os.Getenv("WB2A_API_KEY"); v != "" {
		c.APIKey = v
	}
	if v := os.Getenv("WB2A_AUTH_DIR"); v != "" {
		c.AuthDir = v
	}
	if v := os.Getenv("WB2A_STATE_FILE"); v != "" {
		c.StateFile = v
	}
	if v := os.Getenv("WB2A_SOFT_RATE"); v != "" {
		c.Cooldown.SoftRate = v
	}
	if v := os.Getenv("WB2A_SOFT_RATE_MAX"); v != "" {
		c.Cooldown.SoftRateMax = v
	}
	if v := os.Getenv("WB2A_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Upstream.TimeoutSeconds = n
		}
	}
	if v := os.Getenv("WB2A_HEADER_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Upstream.HeaderTimeoutSeconds = n
		}
	}
	if v := os.Getenv("WB2A_IDLE_TIMEOUT_SECONDS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Upstream.IdleTimeoutSeconds = n
		}
	}
	if v := os.Getenv("WB2A_USER_AGENT"); v != "" {
		c.Upstream.UserAgent = v
	}
	if v := os.Getenv("WB2A_DEVICE_TOKEN"); v != "" {
		c.Upstream.DeviceToken = v
	}
	if v := os.Getenv("WB2A_DEVICE_TOKEN_FILE"); v != "" {
		c.Upstream.DeviceTokenFile = v
	}
	if v := os.Getenv("WB2A_CLIENT_NAME"); v != "" {
		c.Upstream.ClientName = v
	}
	if v := os.Getenv("WB2A_CLIENT_VERSION"); v != "" {
		c.Upstream.ClientVersion = v
	}
	if v := os.Getenv("WB2A_CLI_VERSION"); v != "" {
		c.Upstream.CliVersion = v
	}
	if v := os.Getenv("WB2A_PASSTHROUGH_IP"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Upstream.PassthroughIP = b
		}
	}
	if v := os.Getenv("WB2A_GZIP_BODY"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Upstream.GzipBody = b
		}
	}
	if v := os.Getenv("WB2A_SANITIZE_FINGERPRINTS"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Features.SanitizeBlacklistFingerprints = b
		}
	}
	if v := os.Getenv("WB2A_PROMPT_MODE"); v != "" {
		c.Prompt.Mode = v
	}
	if v := os.Getenv("WB2A_PROMPT_FILE"); v != "" {
		c.Prompt.File = v
	}
	if v := os.Getenv("WB2A_EXPIRING_SOON"); v != "" {
		c.Pool.ExpiringSoon = v
	}
	if v := os.Getenv("WB2A_CREDIT_EXHAUSTED"); v != "" {
		c.Pool.CreditExhausted = v
	}
	if v := strings.TrimSpace(os.Getenv("WB2A_PROXIES")); v != "" {
		var table map[string]string
		if err := json.Unmarshal([]byte(v), &table); err == nil {
			c.Proxies = table
		} else {
			// 静默丢弃会让上游以「空线路表」启动，随后每个绑了线路的账号都报
			// 「上游没有配置任何线路」—— 错误指向 config.json，真正的原因却是这个
			// 环境变量。applyEnv 没有 error 返回，至少把原因说出来。
			log.Printf("WARN: WB2A_PROXIES 不是合法的 JSON 对象，已忽略：%v", err)
		}
	}
	if v := os.Getenv("WB2A_ADMIN_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Admin.Enabled = b
		}
	}
	if v := os.Getenv("WB2A_ADMIN_AUDIT_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Admin.AuditEnabled = b
		}
	}
	if v := os.Getenv("WB2A_ADMIN_AUDIT_FILE"); v != "" {
		c.Admin.AuditFile = v
	}
	if v := os.Getenv("WB2A_BUDGET_DAILY_CREDIT_LIMIT"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			c.Budget.DailyCreditLimit = f
		}
	}
	// 排程段的台账与当日失败重试（schedule.*）。三个键都进 env：容器部署改这一组
	// 往往只为「补跑一次」或「把台账落到卷上」，不该逼着用户去改挂载的 config.json。
	if v := os.Getenv("WB2A_SCHEDULE_LEDGER_FILE"); v != "" {
		c.Schedule.LedgerFile = v
	}
	if v := os.Getenv("WB2A_SCHEDULE_RETRY_DELAY_MINUTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Schedule.RetryDelayMinutes = n
		}
	}
	if v := os.Getenv("WB2A_SCHEDULE_RETRY_MAX_PER_DAY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Schedule.RetryMaxPerDay = n
		}
	}
	if v := os.Getenv("WB2A_METRICS_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Metrics.Enabled = b
		}
	}
	if v := os.Getenv("WB2A_ALERTING_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Alerting.Enabled = b
		}
	}
	if v := os.Getenv("WB2A_ALERTING_WEBHOOK_URL"); v != "" {
		c.Alerting.WebhookURL = v
	}
	if v := os.Getenv("WB2A_ALERTING_SECRET"); v != "" {
		c.Alerting.Secret = v
	}
	for _, e := range []struct {
		key string
		dst *int
	}{
		{"WB2A_ALERTING_INTERVAL_SECONDS", &c.Alerting.IntervalSeconds},
		{"WB2A_ALERTING_TIMEOUT_SECONDS", &c.Alerting.TimeoutSeconds},
		{"WB2A_ALERTING_STARTUP_GRACE_SECONDS", &c.Alerting.StartupGraceSeconds},
		{"WB2A_ALERTING_MIN_HEALTHY_CN", &c.Alerting.MinHealthyCN},
		{"WB2A_ALERTING_MIN_HEALTHY_GLOBAL", &c.Alerting.MinHealthyGlobal},
		{"WB2A_ALERTING_RECOVER_HEALTHY", &c.Alerting.RecoverHealthy},
		{"WB2A_ALERTING_BREAKER_THRESHOLD", &c.Alerting.BreakerThreshold},
		{"WB2A_ALERTING_FOR_TICKS", &c.Alerting.ForTicks},
		{"WB2A_ALERTING_CLEAR_TICKS", &c.Alerting.ClearTicks},
	} {
		if v := os.Getenv(e.key); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				*e.dst = n
			}
		}
	}
	if v := os.Getenv("WB2A_ALERTING_SEND_RESOLVE"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Alerting.SendResolve = b
		}
	}
	if v := os.Getenv("WB2A_RETRY_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Upstream.RetryEnabled = b
		}
	}
	if v := os.Getenv("WB2A_RETRY_ATTEMPTS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Upstream.RetryAttempts = n
		}
	}
	if v := os.Getenv("WB2A_RETRY_BACKOFF"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			c.Upstream.RetryBackoff = f
		}
	}
	// 图片/能力门禁与工具端点 env 覆盖（容器部署通常只给 env）。
	//
	// 与相邻项不同：**解析失败不静默忽略**，而是保留原值交给 normalize 处理 ——
	// WB2A_MAX_IMAGES=-1 这类值必须让启动失败（负上限无意义），而不是被悄悄
	// 丢掉后按 0（不限）跑起来。非数字同理：留一个非法值比静默当作未设置安全。
	if v := os.Getenv("WB2A_MAX_IMAGES"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			c.Upstream.MaxImages = n
		} else {
			c.Upstream.MaxImages = -1 // 触发 normalize 的「不得为负」报错
		}
	}
	if v := os.Getenv("WB2A_IMAGE_POLICY"); v != "" {
		c.Upstream.ImagePolicy = strings.TrimSpace(v)
	}
	if v := os.Getenv("WB2A_CAPABILITY_GUARD"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Upstream.CapabilityGuard = b
		}
	}
	if v := os.Getenv("WB2A_SEARCH_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Search.Enabled = b
		}
	}
	if v := os.Getenv("WB2A_MCP_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.MCP.Enabled = b
		}
	}
	if v := os.Getenv("WB2A_PROFILES_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Profiles.Enabled = b
		}
	}
	if v := os.Getenv("WB2A_PROFILES_DETECT_ONLY"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			c.Profiles.DetectOnly = b
		}
	}
	if v := os.Getenv("WB2A_AUTH_FILE_MODE"); v != "" {
		c.Auth.FileMode = strings.TrimSpace(v)
	}
	if v := os.Getenv("WB2A_WEIGHT_DEFAULT"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			c.Pool.WeightDefault = f
		}
	}
	if v := os.Getenv("WB2A_MAX_CONCURRENCY_DEFAULT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Pool.MaxConcurrencyDefault = n
		}
	}
	if v := os.Getenv("WB2A_MIN_INTERVAL_DEFAULT"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			c.Pool.MinIntervalDefault = f
		}
	}
	if v := os.Getenv("WB2A_MAX_TOTAL_CONCURRENCY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Pool.MaxTotalConcurrency = n
		}
	}
	if v := os.Getenv("WB2A_ALERTING_MIN_CONSECUTIVE_FAILS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			c.Alerting.MinConsecutiveFails = n
		}
	}
	if v := os.Getenv("WB2A_DNS"); v != "" {
		c.DNSServers = splitCSV(v)
	}
}

func (c *Config) normalize() error {
	var err error
	if strings.TrimSpace(c.Debug.Dir) == "" {
		c.Debug.Dir = "./data"
	}
	if c.Pool.Strategy, err = c.Pool.Strategy.Normalize(); err != nil {
		return fmt.Errorf("pool.strategy: %w", err)
	}
	if c.SoftRateDur, err = time.ParseDuration(c.Cooldown.SoftRate); err != nil {
		return fmt.Errorf("cooldown.soft_rate: %w", err)
	}
	// 空值回落默认 2h（Default() 已置值；此兜底覆盖显式 "" 与 Default() 被绕过的场景）。
	if c.Cooldown.SoftRateMax == "" {
		c.Cooldown.SoftRateMax = "2h"
	}
	if c.SoftRateMaxDur, err = time.ParseDuration(c.Cooldown.SoftRateMax); err != nil {
		return fmt.Errorf("cooldown.soft_rate_max: %w", err)
	}
	// 出口线路表：名字与地址都去空白；scheme 只认 http/https/socks5/socks5h。
	// 这里**启动即校验**：地址写错时让上游起不来（带明确提示），比跑起来以后每个
	// 请求都失败容易发现得多；线路名查不到（账号引用了不存在的名字）则在用时明确报错。
	if len(c.Proxies) > 0 {
		clean := make(map[string]string, len(c.Proxies))
		for name, addr := range c.Proxies {
			n := strings.TrimSpace(name)
			v := strings.TrimSpace(addr)
			// 空条目直接报错而不是静默丢弃：丢掉的话，绑了该名字的账号会在每次
			// 请求时报「未知的出口线路」—— 而真正的原因（半填的配置）本可以在启动
			// 时一眼看到。既然这里是 fail-fast，就 fa 到底。
			if n == "" || v == "" {
				return fmt.Errorf("proxies: 线路名或地址为空（name=%q）", n)
			}
			if _, dup := clean[n]; dup {
				// 两个只差首尾空白的键会折叠成同一个名字，谁生效取决于 map 迭代
				// 顺序 —— 路由变成不确定的，必须拒绝。
				return fmt.Errorf("proxies[%s]: 线路名重复（仅空白差异）", n)
			}
			// `{account}` 是会话模板占位符（面板支持），url.Parse 会因花括号报
			// "invalid userinfo"。校验时先换成固定示例会话名，真实地址在
			// TransportFor 里按账号渲染。
			probe := strings.ReplaceAll(v, "{account}", "probe")
			u, err := url.Parse(probe)
			if err != nil {
				// 代理地址常带 user:password；*url.Error 会原样回显整条地址，
				// 只保留内层原因，别把密码写进启动日志。
				var ue *url.Error
				if errors.As(err, &ue) {
					return fmt.Errorf("proxies[%s]: invalid address: %v", n, ue.Err)
				}
				return fmt.Errorf("proxies[%s]: invalid address", n)
			}
			switch strings.ToLower(u.Scheme) {
			case "http", "https", "socks5", "socks5h":
			default:
				return fmt.Errorf("proxies[%s]: 不支持的协议 %q（只能是 http/https/socks5/socks5h）", n, u.Scheme)
			}
			// Hostname() 而非 Host：`user:pass@:1080` 的 Host 非空但主机名为空。
			if u.Hostname() == "" {
				return fmt.Errorf("proxies[%s]: 地址缺少主机名（scheme %q）", n, u.Scheme)
			}
			clean[n] = v
		}
		c.Proxies = clean
	}
	if c.BreakerCooldownDur, err = time.ParseDuration(c.Pool.BreakerCooldown); err != nil {
		return fmt.Errorf("pool.breaker_cooldown: %w", err)
	}
	if c.BreakerCooldownMaxD, err = time.ParseDuration(c.Pool.BreakerCooldownMax); err != nil {
		return fmt.Errorf("pool.breaker_cooldown_max: %w", err)
	}
	if c.DegradeCooldownDur, err = time.ParseDuration(c.Pool.DegradeCooldown); err != nil {
		return fmt.Errorf("pool.degrade_cooldown: %w", err)
	}
	if c.DegradeCooldownMaxD, err = time.ParseDuration(c.Pool.DegradeCooldownMax); err != nil {
		return fmt.Errorf("pool.degrade_cooldown_max: %w", err)
	}
	if c.SessionTTL, err = time.ParseDuration(c.SessionSticky.TTL); err != nil {
		return fmt.Errorf("session_sticky.ttl: %w", err)
	}
	if c.SessionGCInterval, err = time.ParseDuration(c.SessionSticky.GCInterval); err != nil {
		return fmt.Errorf("session_sticky.gc_interval: %w", err)
	}
	if c.Pool.BreakerThreshold <= 0 {
		c.Pool.BreakerThreshold = 3
	}
	// 连败降权参数缺省归一（非法/未设置回落默认，与 breaker_threshold 同风格）。
	if c.Pool.DegradeThreshold <= 0 {
		c.Pool.DegradeThreshold = 5
	}
	if c.Pool.DegradeCooldown == "" {
		c.Pool.DegradeCooldown = "10m"
	}
	if c.Pool.DegradeCooldownMax == "" {
		c.Pool.DegradeCooldownMax = "2h"
	}
	// global 在途分档：0/负数视为未设置回落默认 2（WAF 403 修复 P1-1）。
	if c.Pool.MaxInFlightGlobal <= 0 {
		c.Pool.MaxInFlightGlobal = 2
	}
	if c.Pool.IdleWeightPerHour <= 0 {
		c.Pool.IdleWeightPerHour = 0.5
	}
	if c.Pool.IdleWeightMax <= 0 {
		c.Pool.IdleWeightMax = 5.0
	}
	// 快过期窗口：空值回落默认 168h（Default 已置；此兜底覆盖显式 ""）；显式 "0"/负值 = 禁用分桶。
	if c.Pool.ExpiringSoon == "" {
		c.Pool.ExpiringSoon = "168h"
	}
	if c.ExpiringSoonDur, err = time.ParseDuration(c.Pool.ExpiringSoon); err != nil {
		return fmt.Errorf("pool.expiring_soon: %w", err)
	}
	if c.ExpiringSoonDur < 0 {
		c.ExpiringSoonDur = 0 // 负值视为禁用，避免 upstream 判定窗口反转
	}
	// 入站读取上限（吸收自 panel issue #100）：空值回落 300s；"0" = 不限制；
	// 负时长无意义，报错（处理风格同 pool.expiring_soon）。
	if c.Server.ReadTimeout == "" {
		c.Server.ReadTimeout = "300s"
	}
	if c.ServerReadTimeoutDur, err = time.ParseDuration(c.Server.ReadTimeout); err != nil {
		return fmt.Errorf("server.read_timeout: %w", err)
	}
	if c.ServerReadTimeoutDur < 0 {
		return fmt.Errorf("server.read_timeout: 负时长 %q 无意义（0 = 不限制）", c.Server.ReadTimeout)
	}
	if c.Server.MaxBodyMB < 0 {
		return fmt.Errorf("server.max_body_mb: %d 不得为负；0 = 不限制", c.Server.MaxBodyMB)
	}
	if c.Panel.SessionHours <= 0 {
		c.Panel.SessionHours = 24
	}
	if c.Pool.AccountDailyCreditLimit < 0 {
		c.Pool.AccountDailyCreditLimit = 0 // 负值视为关闭
	}
	if c.Pool.AccountDailyTokenLimit < 0 {
		c.Pool.AccountDailyTokenLimit = 0 // 负值视为关闭
	}
	// 超大 prompt 保护：阈值缺省 200k（0/负 = 关闭）；等待上限缺省 180s。
	if c.Pool.LargePromptThreshold < 0 {
		c.Pool.LargePromptThreshold = 0
	}
	if strings.TrimSpace(c.Pool.LargePromptMaxWait) == "" {
		c.Pool.LargePromptMaxWait = "180s"
	}
	if c.LargePromptMaxWaitDur, err = time.ParseDuration(c.Pool.LargePromptMaxWait); err != nil {
		return fmt.Errorf("pool.large_prompt_max_wait: %w", err)
	}
	if c.LargePromptMaxWaitDur < 0 {
		return fmt.Errorf("pool.large_prompt_max_wait: 负时长 %q 无意义（0 = 不等待，直接回 429）", c.Pool.LargePromptMaxWait)
	}
	// 国内版对话上游覆盖：空 = 内置默认；非空必须是 http(s) URL。
	if v := strings.TrimSpace(c.Upstream.CNChatBase); v != "" {
		if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
			return fmt.Errorf("upstream.cn_chat_base: 必须以 http:// 或 https:// 开头")
		}
		c.Upstream.CNChatBase = v
	}
	// 11140 处置策略：空值回落 24h；"0" = 立即永久禁用（旧行为）；负时长报错。
	if strings.TrimSpace(c.Pool.AccountFaultHold) == "" {
		c.Pool.AccountFaultHold = "24h"
	}
	if c.AccountFaultHoldDur, err = time.ParseDuration(c.Pool.AccountFaultHold); err != nil {
		return fmt.Errorf("pool.account_fault_hold: %w", err)
	}
	if c.AccountFaultHoldDur < 0 {
		return fmt.Errorf("pool.account_fault_hold: 负时长 %q 无意义（0 = 立即禁用）", c.Pool.AccountFaultHold)
	}
	// 积分耗尽后的冷却时长（issue #78）：空 = 保持「硬冷却到次日 04:00」的旧行为；
	// 填了必须是正时长（负值会让冷却立即到期，等于没冷却 —— 与其静默放行，不如报错）。
	if v := strings.TrimSpace(c.Pool.CreditExhausted); v == "" {
		c.CreditExhaustedDur = 0
	} else {
		d, perr := time.ParseDuration(v)
		if perr != nil {
			return fmt.Errorf("cooldown.credit_exhausted: %w", perr)
		}
		if d <= 0 {
			return fmt.Errorf("cooldown.credit_exhausted: must be a positive duration, got %q", v)
		}
		c.CreditExhaustedDur = d
	}
	// costTier 探索窗口（issue #136）：空值回落默认 30m（Default 已置；此兜底覆盖
	// 显式 ""）；"0" 是合法值（关停，完全回到现状行为），不回落；负值钳 0 同关停
	// （"−5m" 无合理语义）。
	if c.Pool.CostExploreInterval == "" {
		c.Pool.CostExploreInterval = "30m"
	}
	if c.CostExploreIntervalDur, err = time.ParseDuration(c.Pool.CostExploreInterval); err != nil {
		return fmt.Errorf("pool.cost_explore_interval: %w", err)
	}
	if c.CostExploreIntervalDur < 0 {
		c.CostExploreIntervalDur = 0
	}
	if c.Pool.BalanceWindow == "" {
		c.Pool.BalanceWindow = "1h"
	}
	if c.BalanceWindowDur, err = time.ParseDuration(c.Pool.BalanceWindow); err != nil {
		return fmt.Errorf("pool.balance_window: %w", err)
	}
	if c.BalanceWindowDur < 0 {
		c.BalanceWindowDur = 0
	}
	if c.Pool.AcquireTimeout == "" {
		c.Pool.AcquireTimeout = "30s"
	}
	if c.AcquireTimeoutDur, err = time.ParseDuration(c.Pool.AcquireTimeout); err != nil {
		return fmt.Errorf("pool.acquire_timeout: %w", err)
	}
	if c.AcquireTimeoutDur < 0 {
		c.AcquireTimeoutDur = 0
	}
	if c.Pool.MaxQueueDepth < 0 {
		c.Pool.MaxQueueDepth = 0
	}
	if c.Pool.MaxQueueDepth > 4096 {
		c.Pool.MaxQueueDepth = 4096
	}
	if c.Upstream.TimeoutSeconds <= 0 {
		c.Upstream.TimeoutSeconds = 120
	}
	// header 缺省回落 timeout（保"首字节前换号"既有语义）；idle 缺省走内置大值。
	// 任务书约定：0 一律视为"未设置"走默认，真正的"禁用"留待后续（避免歧义）。
	if c.Upstream.HeaderTimeoutSeconds <= 0 {
		c.Upstream.HeaderTimeoutSeconds = c.Upstream.TimeoutSeconds
	}
	if c.Upstream.IdleTimeoutSeconds <= 0 {
		c.Upstream.IdleTimeoutSeconds = 300
	}
	// 上游重试段归一：Enabled=false 时惰性（字段存疑不影响启动）；Enabled=true
	// 时 Attempts 钳 [1,5]、Backoff 钳 [0.25,8]（越界按"填错单位"处理，钳到合法
	// 区间而非报错——与 mirror 的上界理由一致）。
	if c.Upstream.RetryEnabled {
		if c.Upstream.RetryAttempts < 1 {
			c.Upstream.RetryAttempts = 1
		}
		if c.Upstream.RetryAttempts > 5 {
			c.Upstream.RetryAttempts = 5
		}
		if c.Upstream.RetryBackoff < 0.25 {
			c.Upstream.RetryBackoff = 0.25
		}
		if c.Upstream.RetryBackoff > 8 {
			c.Upstream.RetryBackoff = 8
		}
	}
	// 流式韧性归一：心跳周期 0 = 关闭（合法），负数无合理语义 → 启动期报错；
	// first_byte_retry 未配置（nil）默认开启，显式 false 才关闭。
	if c.Upstream.StreamKeepaliveSeconds < 0 {
		return fmt.Errorf("upstream.stream_keepalive_seconds: 不得为负数（0 = 关闭心跳）")
	}
	if c.Upstream.FirstByteRetry == nil {
		c.Upstream.FirstByteRetry = boolPtr(true)
	}
	// 账号级流量整形钳制：weight 钳 (0,1000]、限额钳 [0,256]/[0,3600]/[0,512]。
	if c.Pool.WeightDefault < 0 {
		c.Pool.WeightDefault = 1.0
	}
	if c.Pool.WeightDefault > 1000 {
		c.Pool.WeightDefault = 1000
	}
	if c.Pool.CreditFloor < 0 {
		c.Pool.CreditFloor = 0
	}
	if c.Pool.MaxConcurrencyDefault < 0 {
		c.Pool.MaxConcurrencyDefault = 0
	}
	if c.Pool.MaxConcurrencyDefault > 256 {
		c.Pool.MaxConcurrencyDefault = 256
	}
	if c.Pool.MinIntervalDefault < 0 {
		c.Pool.MinIntervalDefault = 0
	}
	if c.Pool.MinIntervalDefault > 3600 {
		c.Pool.MinIntervalDefault = 3600
	}
	if c.Pool.MaxTotalConcurrency < 0 {
		c.Pool.MaxTotalConcurrency = 0
	}
	if c.Pool.MaxTotalConcurrency > 512 {
		c.Pool.MaxTotalConcurrency = 512
	}
	if !strings.HasPrefix(c.Listen, ":") && !strings.Contains(c.Listen, ":") {
		c.Listen = ":" + c.Listen
	}
	// fail-fast（设计 supplement §4.1）：admin.enabled=true 且 api_key 为空 = 未鉴权的
	// mutation 端点（disable/revive 是可用性操作，风险高于 /status 读泄漏），拒绝启动。
	// 校验放 applyEnv 之后：env 覆盖（WB2A_ADMIN_ENABLED / WB2A_API_KEY）与 config
	// 两条入口最终状态一致拦截。
	if c.Admin.Enabled && strings.TrimSpace(c.APIKey) == "" {
		return fmt.Errorf("admin.enabled=true 但 api_key 为空：请设置 api_key 或将 admin.enabled 置 false")
	}
	// 审计段的 fail-fast，与上面的 admin 校验并列（同属"开了功能就必须给齐参数"）：
	//   - audit_enabled=true 而 admin.enabled=false：审计的对象就是 /admin 端点，
	//     端点不存在时开着审计是个永远不会写一行的空配置——它比报错更危险，因为
	//     运维会以为"审计已经在跑了"。
	//   - 路径为空：无从落盘（Default 已给默认值，走到这里说明被显式置空了）。
	if c.Admin.AuditEnabled {
		if !c.Admin.Enabled {
			return fmt.Errorf("admin.audit_enabled=true 但 admin.enabled=false：审计的对象是 /admin 端点，请同时开启 admin.enabled")
		}
		if strings.TrimSpace(c.Admin.AuditFile) == "" {
			return fmt.Errorf("admin.audit_enabled=true 但 admin.audit_file 为空：请填写审计日志路径或将 admin.audit_enabled 置 false")
		}
	}
	// 预算闸：只有负值非法。0 是"不限"的合法哨兵，**不回落**——把 0 改写成某个
	// 默认上限，等于在老部署上凭空开始拒请求，正是"缺省 = 旧行为"要禁止的事。
	if c.Budget.DailyCreditLimit < 0 {
		return fmt.Errorf("budget.daily_credit_limit: %v 不得为负；0 = 关闭该闸（不限）", c.Budget.DailyCreditLimit)
	}
	// 告警段归一 + fail-fast（enabled=true 且 webhook_url 缺失/非法 → 拒绝启动）。
	// 位置与上面的 admin 校验并列：两者都是"开了功能就必须给齐参数"的启动期拦截。
	if err := c.normalizeAlerting(); err != nil {
		return err
	}
	// 排程段归一（空数组回落默认、ActivityReportCount 归一、小时范围校验）
	// 由 internal/config 统一实现，cmd/server 与 cmd/activity 共用同一份语义。
	if err := c.Schedule.Normalize(); err != nil {
		return err
	}
	if c.Schedule.TaskSweepEnabled {
		c.TaskSweepInterval = time.Duration(c.Schedule.TaskSweepMinutes) * time.Minute
	}
	// 分组密钥表归一并 fail-fast（空密钥 / 非法组名 / 密钥重复）。放在最后：它要用
	// 主 api_key 的**最终值**（env 覆盖之后）做去重比对。
	if err := c.normalizeAPIKeys(); err != nil {
		return err
	}
	if c.Logging.RequestRetentionDays <= 0 {
		c.Logging.RequestRetentionDays = 7
	}
	if c.Logging.RequestArchiveMaxMB <= 0 {
		c.Logging.RequestArchiveMaxMB = 100
	}
	if err := c.normalizeTools(); err != nil {
		return err
	}
	// identity / request_profile 归一与校验（热更字段）。
	if err := c.normalizeIdentity(); err != nil {
		return err
	}

	return c.normalizePrompt()
}

// normalizeIdentity 归一并校验 identity 段与 upstream.request_profile。
//
// 默认值语义：Target 为空回落 WorkBuddy；Replacements 为 nil 时填默认映射
// （显式空 map 保留 = 关闭全部替换）；RequestProfile 空回落 legacy，其余只接受
// legacy / official，非法值 fail-fast（静默回落会让运维以为 official 已生效）。
func (c *Config) normalizeIdentity() error {
	if target := strings.TrimSpace(c.Identity.Target); target == "" {
		c.Identity.Target = "WorkBuddy"
	} else {
		c.Identity.Target = target
	}
	defaults := DefaultIdentity().Replacements
	if c.Identity.Replacements == nil {
		c.Identity.Replacements = defaults
	} else {
		// 用户自定义 map 逐项补齐缺失默认值；已有键保留用户值，绝不覆盖。
		for k, v := range defaults {
			if _, ok := c.Identity.Replacements[k]; !ok {
				c.Identity.Replacements[k] = v
			}
		}
	}
	switch p := strings.ToLower(strings.TrimSpace(c.Upstream.RequestProfile)); p {
	case "":
		c.Upstream.RequestProfile = "legacy"
	case "legacy", "official":
		c.Upstream.RequestProfile = p
	default:
		return fmt.Errorf("upstream.request_profile: %q 不是合法值（legacy / official）", c.Upstream.RequestProfile)
	}
	return nil
}

// normalizeTools 归一并校验图片/能力门禁与工具端点段，以及 auth.file_mode。
//
// 三类校验都是 fail-fast（启动期报错，不静默回落）：
//
//  1. upstream.image_policy 只能是 passthrough / truncate / error。写错时静默回落
//     到 passthrough 会让运维以为「已改成 truncate」而实际仍在透传 —— 配置看起来
//     完全正常，行为却与预期相反。
//  2. upstream.max_images 不得为负（0 = 不限是哨兵值，不回落、不报错）。负上限
//     没有任何语义，只能是笔误。
//  3. auth.file_mode 只能是 ""（未配置 = 保持 0600）/ 0600 / 0640 / 0644。这里只
//     **解析校验**，不调 auth.SetFileMode —— restart-only 字段：normalize 也会被
//     面板保存（ParseConfig）调用，若在那里接线，面板一存配置新建 auth 文件的权限
//     当场就变了，与「重启才生效」的承诺相反。真正的接线在启动期的 applyAuthFileMode。
func (c *Config) normalizeTools() error {
	// policy：空 = 默认 passthrough（Default 已置；此兜底覆盖 Default 被绕过的场景），
	// 大小写不敏感（与 prompt.mode 同风格）。
	switch p := strings.ToLower(strings.TrimSpace(c.Upstream.ImagePolicy)); p {
	case "", "passthrough":
		c.Upstream.ImagePolicy = "passthrough"
	case "truncate":
		c.Upstream.ImagePolicy = "truncate"
	case "error":
		c.Upstream.ImagePolicy = "error"
	default:
		return fmt.Errorf("upstream.image_policy: %q 不是合法值（passthrough / truncate / error）", c.Upstream.ImagePolicy)
	}
	if c.Upstream.MaxImages < 0 {
		return fmt.Errorf("upstream.max_images: %d 不得为负；0 = 不限", c.Upstream.MaxImages)
	}

	// file_mode：空 = 不设覆盖（保持现状 0600）。非空按**字面量**严格比对，
	// 不走 ParseUint —— "6000" 能过 ParseUint（=0o6000，setuid 位），"0640x" 不能，
	// 但两者都不该被当成「合法权限」；"600"（漏前导 0）也拒绝，避免八进制歧义。
	mode := strings.TrimSpace(c.Auth.FileMode)
	switch mode {
	case "":
		c.AuthFileMode = 0
		c.AuthFileModeSet = false
	case "0600":
		c.AuthFileMode = 0o600
		c.AuthFileModeSet = true
	case "0640":
		c.AuthFileMode = 0o640
		c.AuthFileModeSet = true
	case "0644":
		c.AuthFileMode = 0o644
		c.AuthFileModeSet = true
	default:
		return fmt.Errorf("auth.file_mode: %q 不是合法值（0600 / 0640 / 0644；空 = 保持现状 0600）", c.Auth.FileMode)
	}
	return nil
}

// applyAuthFileMode 把 auth.file_mode 接到进程级的 auth.SetFileMode（**仅启动期**）。
//
// 空值 = 不碰进程级覆盖（保持 auth 包默认 0600 或上一次显式设置），与
// TestApplyAuthFileModeEmptyKeepsCurrent 锁定的语义一致：未配置就不应该有副作用。
// 非空时 mode 已在 normalizeTools 里校验过，这里仍接 SetFileMode 的错误 —— 它是
// 允许集合的**唯一实现方**，复制一份判断迟早漂移。
func applyAuthFileMode(c *Config) error {
	if !c.AuthFileModeSet {
		return nil
	}
	if err := auth.SetFileMode(c.AuthFileMode); err != nil {
		return fmt.Errorf("auth.file_mode: %w", err)
	}
	return nil
}

// normalizeAlerting 归一并校验 alerting 段。
//
// 三件事：
//  1. 周期/宽限/拍数：0（未设置）回落默认；**负值报错**（负数无合理语义，静默回落
//     会掩盖配置笔误）。
//  2. 阈值：min_healthy_cn / min_healthy_global / breaker_threshold 的 **0 是合法
//     哨兵 = 关闭该规则**，不回落、不报错；只有负值报错。recover_healthy 的 0
//     回落默认 1（0 会让迟滞失效：healthy>=0 恒为真 → 告警立刻解除）。
//  3. enabled=true 时 webhook_url 必须非空且 scheme ∈ {http,https}、有主机名——
//     fail-fast 而非运行时空转（风格同 admin.enabled + 空 api_key）。
func (c *Config) normalizeAlerting() error {
	a := &c.Alerting

	for _, f := range []struct {
		name string
		val  int
	}{
		{"alerting.min_healthy_cn", a.MinHealthyCN},
		{"alerting.min_healthy_global", a.MinHealthyGlobal},
		{"alerting.breaker_threshold", a.BreakerThreshold},
		{"alerting.recover_healthy", a.RecoverHealthy},
		{"alerting.interval_seconds", a.IntervalSeconds},
		{"alerting.timeout_seconds", a.TimeoutSeconds},
		{"alerting.startup_grace_seconds", a.StartupGraceSeconds},
		{"alerting.for_ticks", a.ForTicks},
		{"alerting.clear_ticks", a.ClearTicks},
		{"alerting.min_consecutive_fails", a.MinConsecutiveFails},
	} {
		if f.val < 0 {
			return fmt.Errorf("%s: 不得为负", f.name)
		}
	}

	if a.IntervalSeconds == 0 {
		a.IntervalSeconds = 30
	}
	if a.TimeoutSeconds == 0 {
		a.TimeoutSeconds = 5
	}
	if a.StartupGraceSeconds == 0 {
		a.StartupGraceSeconds = 30
	}
	if a.ForTicks == 0 {
		a.ForTicks = 2
	}
	if a.ClearTicks == 0 {
		a.ClearTicks = 2
	}
	if a.RecoverHealthy == 0 {
		a.RecoverHealthy = 1
	}

	if a.Enabled {
		raw := strings.TrimSpace(a.WebhookURL)
		if raw == "" {
			return fmt.Errorf("alerting.enabled=true 但 alerting.webhook_url 为空：请填写告警投递地址或将 alerting.enabled 置 false")
		}
		u, err := url.Parse(raw)
		if err != nil {
			return fmt.Errorf("alerting.webhook_url: %w", err)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return fmt.Errorf("alerting.webhook_url: scheme 必须是 http 或 https，got %q", u.Scheme)
		}
		if u.Host == "" {
			return fmt.Errorf("alerting.webhook_url: 缺少主机名")
		}
	}
	return nil
}

// normalizePrompt 校验 prompt.mode 并按 file 加载提示词文本（custom/append 模式）。
//
// mode 非法（非 custom/append/passthrough）启动报错，避免静默回落到某一分支；
// custom/append 模式下 file 非空但不可读 → 报错（fail fast），file 空 → 用内置默认
// （两模式共用同一加载路径，PromptText 均非空）。
// passthrough 模式不加载文本（透传客户端原始 system，文本在降级时用 prompt.Degraded）。
// apiKeyGroupRe 分组名的合法字符集：小写字母/数字开头，其后可含小写字母、数字、下划线、
// 连字符，总长 ≤32。
//
// 为什么要卡大小写与空白：组名要靠"与账号 auth 文件里的 groups **精确相等**"才生效
// （auth.MatchesGroups 不做大小写折叠）。配置侧宽松的话，一个 "Internal" 会安静地
// 匹配不到任何标了 "internal" 的账号 —— 表现为"配了分组却一把号都拿不到"，而配置
// 本身看起来完全正常。故在此 fail-fast，把错误挡在启动期。
var apiKeyGroupRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// normalizeAPIKeys 归一并校验 api_keys 段（分组密钥表）。
//
// fail-fast 三则（风格同 admin.enabled + 空 api_key：开了功能就必须给齐参数）：
//  1. key 为空 → 报错。空密钥等于"任何空 Bearer 都能过"，是纯提权而非笔误容错。
//  2. 组名不合规（见 apiKeyGroupRe）→ 报错（理由见该变量注释）。
//  3. 密钥指纹重复（**含与主 api_key 重复**）→ 报错。匹配是遍历后取最后一个命中，
//     重复条目的 groups 绑定会被静默忽略 —— 配了不生效，比配错更难发现。
//
// groups 归一：去首尾空白、丢弃空串、按首次出现顺序去重；整段为空切片 = 不限分组
// （合法语义，不是错误）。空数组与"省略 groups 键"等价。
func (c *Config) normalizeAPIKeys() error {
	if len(c.APIKeys) == 0 {
		return nil
	}
	fpSeen := make(map[string]string, len(c.APIKeys)+1) // 指纹 → 人类可读的条目描述
	if k := strings.TrimSpace(c.APIKey); k != "" {
		fpSeen[apiKeyFP(k)] = "api_key（主密钥）"
	}
	for i := range c.APIKeys {
		e := &c.APIKeys[i]
		e.Key = strings.TrimSpace(e.Key)
		if e.Key == "" {
			return fmt.Errorf("api_keys[%d].key 为空：空密钥等于放行任何空 Bearer，请填写密钥或删除该条目", i)
		}
		e.Name = strings.TrimSpace(e.Name)
		label := fmt.Sprintf("api_keys[%d]", i)
		if e.Name != "" {
			label += "（" + e.Name + "）"
		}
		fp := apiKeyFP(e.Key)
		if prev, dup := fpSeen[fp]; dup {
			return fmt.Errorf("%s 与 %s 的密钥相同（指纹 %s）：重复密钥会让后者的 groups 绑定被静默忽略",
				label, prev, fp)
		}
		fpSeen[fp] = label

		if len(e.Groups) == 0 {
			e.Groups = nil
		} else {
			norm := make([]string, 0, len(e.Groups))
			gSeen := make(map[string]bool, len(e.Groups))
			for _, g := range e.Groups {
				g = strings.TrimSpace(g)
				if g == "" {
					continue
				}
				if !apiKeyGroupRe.MatchString(g) {
					return fmt.Errorf("%s.groups 含非法组名 %q：须匹配 %s（组名要与账号文件的 groups 精确相等才生效，不接受大写与空白）",
						label, g, apiKeyGroupRe.String())
				}
				if gSeen[g] {
					continue
				}
				gSeen[g] = true
				norm = append(norm, g)
			}
			if len(norm) == 0 {
				norm = nil
			}
			e.Groups = norm
		}
		if err := normalizeKeyProfiles(e, label); err != nil {
			return err
		}
	}
	return nil
}

// apiKeyProfiles 合法的 profile 取值（契约 §1 的 4 个，外加 "*" = 任意）。
//
// 白名单式校验，而不是「看起来像 cn-*/intl-* 就放行」：profiles 是**限制**，
// 把拼错的值静默丢掉会让「本来想限制成 intl-cli」的密钥变成不限 —— 隔离静默
// 失效。宁可启动失败，让人当场看到拼写错误。
var apiKeyProfiles = map[string]bool{
	"cn-cli": true, "cn-work": true, "intl-cli": true, "intl-work": true, "*": true,
}

// normalizeKeyProfiles 归一化单个密钥条目的 profiles：去空白/空串/去重，并校验取值。
// 空集合 = nil（不限，与省略该键等价）。
func normalizeKeyProfiles(e *APIKeyEntry, label string) error {
	if len(e.Profiles) == 0 {
		e.Profiles = nil
		return nil
	}
	norm := make([]string, 0, len(e.Profiles))
	seen := make(map[string]bool, len(e.Profiles))
	for _, p := range e.Profiles {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !apiKeyProfiles[p] {
			return fmt.Errorf("%s.profiles 含非法 profile %q：只能是 cn-cli / cn-work / intl-cli / intl-work，或 \"*\" 表示任意",
				label, p)
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		norm = append(norm, p)
	}
	if len(norm) == 0 {
		norm = nil
	}
	e.Profiles = norm
	return nil
}

// apiKeyFP 密钥指纹（sha256 前 16 位 hex）。与 nginx 侧的 sync-nginx-key.sh、
// internal/server 的审计指纹同口径，仅用于去重与日志溯源，**不落明文**。
func apiKeyFP(k string) string {
	sum := sha256.Sum256([]byte(k))
	return hex.EncodeToString(sum[:])[:16]
}

// buildAuthKeys 把配置展开成 handler 的鉴权密钥表。
//
// 主密钥（cfg.APIKey）排第一且 Groups 为空 = 不限分组，保持"主密钥 = 全权"的既有
// 语义：既有客户端拿的是同一把 key，行为与改动前逐字一致。
// 分组密钥随后追加，各自携带自己的可见分组。
//
// 两者都为空 → 返回 nil，handler 视作"不鉴权部署"（现状语义）。
func buildAuthKeys(cfg *Config) []server.AuthKey {
	// 刻意用 nil 零值切片而非 make(...,0,...)：全空时返回 nil（"无非配置"的干净语义），
	// 与 handler 侧 len()>0 的判断等价，但避免出现空切片与非 nil 的差异。
	var out []server.AuthKey
	if k := strings.TrimSpace(cfg.APIKey); k != "" {
		out = append(out, server.AuthKey{Key: k, Name: "主密钥"})
	}
	for _, e := range cfg.APIKeys {
		// Profiles 复制一份：handler 侧把它当**鉴权判据**用，共享底层数组会让
		// 任何一次改写放宽全局白名单（Groups 的历史写法是共享，不动它以免改变
		// 既有语义；新增字段从一开始就复制）。
		var profiles []string
		if len(e.Profiles) > 0 {
			profiles = append([]string(nil), e.Profiles...)
		}
		out = append(out, server.AuthKey{
			Key: e.Key, Name: e.Name, Groups: e.Groups, Models: e.Models, Realm: e.Realm,
			Profiles: profiles,
		})
	}
	return out
}

func (c *Config) normalizePrompt() error {
	switch m := strings.ToLower(strings.TrimSpace(c.Prompt.Mode)); m {
	case "", "passthrough":
		c.Prompt.Mode = "passthrough" // 缺省 passthrough：默认透传客户端原始 system
	case "custom":
		c.Prompt.Mode = "custom"
	case "append":
		c.Prompt.Mode = "append"
	default:
		return fmt.Errorf("prompt.mode: %q 不是合法值（custom / append / passthrough）", c.Prompt.Mode)
	}
	if c.Prompt.Mode == "custom" || c.Prompt.Mode == "append" {
		text, err := prompt.Load(c.Prompt.Mode, c.Prompt.File)
		if err != nil {
			return err
		}
		c.PromptText = text
	}
	return nil
}

// ParseConfig 从 JSON 字节解析配置（Default + Unmarshal + normalize），供面板保存配置时校验：
// 不读环境变量（避免 env 覆盖面板提交值），不写盘。
func ParseConfig(raw []byte) (*Config, error) {
	c := Default()
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, c); err != nil {
			return nil, fmt.Errorf("parse config: %w", err)
		}
	}
	if err := c.normalize(); err != nil {
		return nil, err
	}
	return c, nil
}

// splitCSV 逗号分隔 → 去空白、丢空项（WB2A_DNS 用）。
func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
