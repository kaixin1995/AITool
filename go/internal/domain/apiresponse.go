package domain

import "encoding/json"

// APIResponse 统一响应信封（红线 3）：四键固定输出，camelCase。
// 对齐 .NET ApiResponse<T>；空切片由调用方保证非 nil（nil → [] 归一在 MarshalJSON 外层处理，
// 除非字段显式允许 null）。
type APIResponse[T any] struct {
	Success   bool   `json:"success"`
	Data      T      `json:"data"`
	Message   string `json:"message"`
	ErrorCode string `json:"errorCode"`
}

// OK 成功响应。
func OK[T any](data T) APIResponse[T] {
	return APIResponse[T]{Success: true, Data: data}
}

// Fail 失败响应。
func Fail(message, errorCode string) APIResponse[json.RawMessage] {
	return APIResponse[json.RawMessage]{Success: false, Data: json.RawMessage("null"), Message: message, ErrorCode: errorCode}
}

// 分页信封（管理端列表通用形态，对齐前端 api 层解包）。
type Paged[T any] struct {
	Items       T    `json:"items"`
	Total       int  `json:"total"`
	Page        int  `json:"page"`
	PageSize    int  `json:"pageSize"`
	TotalPages  int  `json:"totalPages"`
	HasNextPage bool `json:"hasNextPage"`
}

// 常用错误码（对齐 .NET）。
const (
	ErrUnauthenticated = "unauthenticated"
	ErrInvalidBody     = "invalid_body"
	ErrNotFound        = "not_found"
	ErrForbidden       = "forbidden"
	ErrConflict        = "conflict"
	ErrInternal        = "internal_error"
	ErrValidation      = "validation_failed"
)
