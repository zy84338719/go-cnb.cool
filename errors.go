package cnb

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// 错误哨兵, 便于 errors.Is 判断 (无需先 errors.As 到 *ErrorResponse):
//
//	if errors.Is(err, cnb.ErrNotFound) { ... }
var (
	ErrNotFound         = errors.New("cnb: not found")
	ErrUnauthorized     = errors.New("cnb: unauthorized")
	ErrForbidden        = errors.New("cnb: forbidden")
	ErrRateLimited      = errors.New("cnb: rate limited")
	ErrResponseTooLarge = errors.New("cnb: response body exceeds configured limit")
)

// errorPreviewRunes 是错误文案中服务端消息/响应体的最大保留字符数 (按 rune 计).
const errorPreviewRunes = 256

// ErrorResponse 是 CNB API 返回非 2xx/3xx 状态码时的错误.
//
// CNB 错误体结构: {"errcode": 404, "errmsg": "not found", "errparam": {...}}.
// 非 JSON 错误体时原文保存在 RawBody 字段.
//
// ErrorResponse 实现了 Unwrap: 404/401/403/429 会分别解包为
// ErrNotFound/ErrUnauthorized/ErrForbidden/ErrRateLimited, 因此
// errors.Is(err, cnb.ErrNotFound) 与 errors.As(err, &errResp) 都可用.
type ErrorResponse struct {
	Response *http.Response `json:"-"` // 对应的 HTTP 响应

	ErrCode  int            `json:"errcode"` // CNB 业务错误码
	ErrMsg   string         `json:"errmsg"`  // 错误信息
	ErrParam map[string]any `json:"errparam"`

	// RawBody 是原始错误响应体 (已读入内存, 便于排查).
	RawBody string `json:"-"`
	// Truncated 表示响应体因超过 WithMaxResponseBytes 上限而被截断.
	Truncated bool `json:"-"`
}

func (e *ErrorResponse) Error() string {
	if e == nil {
		return "cnb: nil error response"
	}
	code := 0
	if e.Response != nil {
		code = e.Response.StatusCode
	}
	if e.ErrMsg != "" || e.ErrCode != 0 {
		return fmt.Sprintf("cnb: API error %d (errcode=%d): %s",
			code, e.ErrCode, truncateRunes(e.ErrMsg, errorPreviewRunes))
	}
	body := e.RawBody
	if body == "" {
		body = "(empty body)"
	}
	msg := fmt.Sprintf("cnb: API error %d: %s", code, truncateRunes(body, errorPreviewRunes))
	if e.Truncated {
		msg += " (body truncated)"
	}
	return msg
}

// Is 支持 errors.Is(err, ErrResponseTooLarge) 判断错误体是否被截断,
// 同时不影响 Unwrap 返回的状态码哨兵.
func (e *ErrorResponse) Is(target error) bool {
	return target == ErrResponseTooLarge && e != nil && e.Truncated
}

// Unwrap 按 HTTP 状态码返回对应哨兵错误, 支持 errors.Is 链式判断.
func (e *ErrorResponse) Unwrap() error {
	if e == nil || e.Response == nil {
		return nil
	}
	switch e.Response.StatusCode {
	case http.StatusNotFound:
		return ErrNotFound
	case http.StatusUnauthorized:
		return ErrUnauthorized
	case http.StatusForbidden:
		return ErrForbidden
	case http.StatusTooManyRequests:
		return ErrRateLimited
	}
	return nil
}

// IsNotFound 判断是否为资源不存在 (HTTP 404).
func (e *ErrorResponse) IsNotFound() bool {
	return e != nil && e.Response != nil && e.Response.StatusCode == http.StatusNotFound
}

// IsUnauthorized 判断是否为令牌无效/未登录 (HTTP 401).
func (e *ErrorResponse) IsUnauthorized() bool {
	return e != nil && e.Response != nil && e.Response.StatusCode == http.StatusUnauthorized
}

// IsForbidden 判断是否为无权限 (HTTP 403).
func (e *ErrorResponse) IsForbidden() bool {
	return e != nil && e.Response != nil && e.Response.StatusCode == http.StatusForbidden
}

// IsRateLimited 判断是否被限流 (HTTP 429).
func (e *ErrorResponse) IsRateLimited() bool {
	return e != nil && e.Response != nil && e.Response.StatusCode == http.StatusTooManyRequests
}

// StatusCode 返回 HTTP 状态码 (无响应时返回 0), 便于日志/指标打点.
func (e *ErrorResponse) StatusCode() int {
	if e == nil || e.Response == nil {
		return 0
	}
	return e.Response.StatusCode
}

func newErrorResponse(resp *Response, body []byte) *ErrorResponse {
	errResp := &ErrorResponse{
		Response: resp.Response,
		RawBody:  string(body),
	}
	if len(body) > 0 {
		_ = json.Unmarshal(body, errResp)
	}
	return errResp
}

// AsErrorResponse 是 errors.As(err, &*ErrorResponse) 的便捷封装.
func AsErrorResponse(err error, target **ErrorResponse) bool {
	return errors.As(err, target)
}

// truncateRunes 按 rune 截断字符串, 避免把多字节 UTF-8 字符切成半个.
// n <= 0 时返回空串; 未超长时原样返回.
func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	// 非法 UTF-8 (二进制错误体等) 先替换为 U+FFFD, 保证截断结果是合法文本.
	s = strings.ToValidUTF8(s, "\uFFFD")
	count := 0
	for i := range s {
		if count == n {
			return s[:i] + "..."
		}
		count++
	}
	return s
}
