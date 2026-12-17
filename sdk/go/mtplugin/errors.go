package mtplugin

import "fmt"

// JSON-RPC 2.0 标准错误码与协议 v2 自定义错误码。宿主按错误码决定隐藏、冷却还是退避。
const (
	CodeParseError     = -32700 // 请求不是合法 JSON
	CodeInvalidRequest = -32600 // 不是合法的 JSON-RPC 请求
	CodeMethodNotFound = -32601 // 方法不存在：宿主记住该能力缺失
	CodeInvalidParams  = -32602 // 参数错误
	CodeInternal       = -32603 // 插件内部错误
	CodeServerError    = -32000 // 普通业务错误
	CodeUnsupported    = -32004 // 不支持该操作（沿用 v1 含义）

	CodeNotConfigured       = -32001 // 未配置（例如没填 Key）：宿主整块隐藏，不显示 0
	CodeUnauthorized        = -32002 // 无权限：宿主隐藏对应模块，24 小时后再试
	CodeUpstreamUnavailable = -32003 // 上游不可用：宿主退避重试
	CodeRateLimited         = -32029 // 限流：宿主按 data.retryAfterSec 冷却
)

// Error 是返回给宿主的 JSON-RPC 错误对象。处理函数返回 *Error 时原样透传，
// 返回其他 error 时按 CodeInternal 处理。
type Error struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (e *Error) Error() string { return fmt.Sprintf("mtplugin: %d %s", e.Code, e.Message) }

// NewError 构造任意错误码的错误。
func NewError(code int, message string, data any) *Error {
	return &Error{Code: code, Message: message, Data: data}
}

// InvalidParams 表示宿主传入的参数不合法。
func InvalidParams(message string) *Error {
	return &Error{Code: CodeInvalidParams, Message: message}
}

// NotConfigured 表示插件缺少必要配置（如 API Key）。宿主会隐藏对应功能并提示填写。
func NotConfigured(message string) *Error {
	return &Error{Code: CodeNotConfigured, Message: message}
}

// UnauthorizedData 是 CodeUnauthorized 的 data 字段。
type UnauthorizedData struct {
	Capability string `json:"capability,omitempty"`
}

// Unauthorized 表示当前凭据没有某项能力的权限，capability 写明未授权的能力名或数据集名
// （如 cn.limit_up_pool）。同时把它加进 health.check 的 unauthorized 列表，宿主才能在插件页列出。
func Unauthorized(message, capability string) *Error {
	e := &Error{Code: CodeUnauthorized, Message: message}
	if capability != "" {
		e.Data = UnauthorizedData{Capability: capability}
	}
	return e
}

// RateLimitedData 是 CodeRateLimited 的 data 字段。
type RateLimitedData struct {
	RetryAfterSec int    `json:"retryAfterSec"`
	Upstream      string `json:"upstream,omitempty"`
}

// RateLimited 表示上游限流，retryAfterSec 是建议的冷却秒数。
func RateLimited(message string, retryAfterSec int, upstream string) *Error {
	if retryAfterSec < 0 {
		retryAfterSec = 0
	}
	return &Error{Code: CodeRateLimited, Message: message, Data: RateLimitedData{RetryAfterSec: retryAfterSec, Upstream: upstream}}
}

// UpstreamData 是 CodeUpstreamUnavailable 的 data 字段。
type UpstreamData struct {
	Upstream string `json:"upstream,omitempty"`
}

// UpstreamUnavailable 表示上游暂时不可用（超时、5xx、连接被断开）。
func UpstreamUnavailable(message, upstream string) *Error {
	e := &Error{Code: CodeUpstreamUnavailable, Message: message}
	if upstream != "" {
		e.Data = UpstreamData{Upstream: upstream}
	}
	return e
}
