package clientemulation

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
)

// ValidateHeaderPair 校验单条自定义请求头名称与值，拒绝空白头名及 CR/LF/NUL/控制字符注入。
func ValidateHeaderPair(name, value string) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("自定义请求头名称不能为空")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == ':' || unicode.IsSpace(r) {
			return fmt.Errorf("自定义请求头名称含非法字符: %q", name)
		}
	}
	for _, r := range value {
		if (r < 0x20 && r != '\t') || r == 0x7f {
			return fmt.Errorf("自定义请求头 %q 的值含禁用控制字符", name)
		}
	}
	return nil
}

// ValidateHeadersMap 校验请求头映射表中全部键值。
func ValidateHeadersMap(headers map[string]string) error {
	for k, v := range headers {
		if err := ValidateHeaderPair(k, v); err != nil {
			return err
		}
	}
	return nil
}

// ValidateHeadersJSON 校验 JSON Object 格式的请求头配置及每条键值合法性。
func ValidateHeadersJSON(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return err
	}
	if m == nil {
		return fmt.Errorf(`必须是一个 JSON Object（如 {"key": "value"}）`)
	}
	return ValidateHeadersMap(m)
}
