package domain

// APIResponse 统一响应信封（红线 3），对齐 .NET ApiResponse<T>：
//   - 键序 success / message / errorCode / data（C# 基类属性在前，派生类的 Data 在后）
//   - Message / ErrorCode 为可空引用：未提供时输出显式 null（System.Text.Json 默认不省略）
//   - 空切片由调用方保证非 nil（nil → [] 归一在 MarshalJSON 外层处理，除非字段显式允许 null）
type APIResponse[T any] struct {
	Success   bool    `json:"success"`
	Message   *string `json:"message"`
	ErrorCode *string `json:"errorCode"`
	Data      T       `json:"data"`
}

// StatusResponse 对齐非泛型 ApiResponse（ApiResponse.Ok(message) / ApiResponse.Fail(message, errorCode)）：
// 没有 data 键。.NET 里「仅提示语」的成功与绝大多数失败响应都用它。
type StatusResponse struct {
	Success   bool    `json:"success"`
	Message   *string `json:"message"`
	ErrorCode *string `json:"errorCode"`
}

// TextPtr 空串 → nil（输出 null）。
func TextPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// OK 成功响应（带 data）。message 可空。
func OK[T any](data T, message ...string) APIResponse[T] {
	var msg string
	if len(message) > 0 {
		msg = message[0]
	}
	return APIResponse[T]{Success: true, Message: TextPtr(msg), Data: data}
}

// Fail 失败响应（ApiResponse.Fail<T>：带 data 键，值为 T 零值）。仅当 .NET 侧确实返回泛型失败时使用，
// 否则用 Failure（无 data 键）。
func Fail[T any](message, errorCode string) APIResponse[T] {
	return APIResponse[T]{Success: false, Message: TextPtr(message), ErrorCode: TextPtr(errorCode)}
}

// Status 非泛型成功响应（ApiResponse.Ok(message)）。
func Status(message string) StatusResponse {
	return StatusResponse{Success: true, Message: TextPtr(message)}
}

// Failure 非泛型失败响应（ApiResponse.Fail(message, errorCode)）。
func Failure(message, errorCode string) StatusResponse {
	return StatusResponse{Success: false, Message: TextPtr(message), ErrorCode: TextPtr(errorCode)}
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
