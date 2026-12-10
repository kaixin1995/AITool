// Package config 宿主配置：appsettings.json 兼容加载 + 环境变量覆盖。
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Settings 对齐 .NET appsettings.json 关键节；字段名保持 .NET 节键大小写。
type Settings struct {
	Server struct {
		Port int    `json:"Port"`
		Bind string `json:"Bind,omitempty"` // 默认 0.0.0.0
	} `json:"Server"`
	ProxyForwarding struct {
		RequestTimeoutSeconds int `json:"RequestTimeoutSeconds"`
		RetryCount            int `json:"RetryCount"`
	} `json:"ProxyForwarding"`
	Jwt struct {
		Issuer             string `json:"Issuer"`
		Audience           string `json:"Audience"`
		SigningKey         string `json:"SigningKey"`
		AccessTokenMinutes int    `json:"AccessTokenMinutes"`
		RefreshTokenDays   int    `json:"RefreshTokenDays"`
	} `json:"Jwt"`
	NativeMemory struct {
		GCMemoryLimitBytes      int64 `json:"GCMemoryLimitBytes"`      // 0=不设置（GOMEMLIMIT）
		GOGC                    int   `json:"GOGC"`                    // 0=不设置（默认 100）
		FreeOSMemoryIdleSeconds int   `json:"FreeOSMemoryIdleSeconds"` // 在飞 0 且静默 N 秒后归还内存；0=关闭
		MallocArenaMax          int   `json:"MallocArenaMax"`          // Linux glibc；Go 直译为 no-op（保留兼容）
	} `json:"NativeMemory"`
	Logging struct {
		Dir   string `json:"Dir"`   // 日志目录，默认 ./logs
		Level string `json:"Level"` // debug/info/warn/error，默认 info
	} `json:"Logging"`
	Swagger struct {
		Enabled bool `json:"Enabled"`
	} `json:"Swagger"`
}

// Defaults 返回带默认值的配置（对齐 .NET：端口 15029、超时 60/重试 1）。
func Defaults() *Settings {
	s := &Settings{}
	s.Server.Port = 15029
	s.Server.Bind = "0.0.0.0"
	s.ProxyForwarding.RequestTimeoutSeconds = 60
	s.ProxyForwarding.RetryCount = 1
	s.Jwt.Issuer = "AITool"
	s.Jwt.Audience = "AITool"
	s.Jwt.AccessTokenMinutes = 15
	s.Jwt.RefreshTokenDays = 7
	s.NativeMemory.GOGC = 50
	s.NativeMemory.FreeOSMemoryIdleSeconds = 60
	s.Logging.Dir = "logs"
	s.Logging.Level = "info"
	return s
}

// Load 读取配置文件（不存在时用默认值），随后应用环境变量覆盖。
func Load(path string) (*Settings, error) {
	s := Defaults()
	if path != "" {
		data, err := os.ReadFile(path)
		if err == nil {
			if err := json.Unmarshal(data, s); err != nil {
				return nil, fmt.Errorf("config: 解析 %s 失败: %w", path, err)
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	applyEnvOverrides(s)
	return s, nil
}

// applyEnvOverrides 兼容 .NET 分节环境变量：Server__Port / ASPNETCORE_URLS / Logging__* / NativeMemory__* / Jwt__SigningKey。
func applyEnvOverrides(s *Settings) {
	if v := strings.TrimSpace(os.Getenv("Server__Port")); v != "" {
		if p, err := strconv.Atoi(v); err == nil {
			s.Server.Port = p
		}
	}
	if v := strings.TrimSpace(os.Getenv("Server__Bind")); v != "" {
		s.Server.Bind = v
	}
	if v := os.Getenv("ASPNETCORE_URLS"); v != "" {
		// 取最后一个 http://host:port 的端口
		for _, part := range strings.Split(v, ";") {
			part = strings.TrimSpace(part)
			if i := strings.LastIndex(part, ":"); i >= 0 {
				if p, err := strconv.Atoi(strings.TrimSuffix(part[i+1:], "/")); err == nil && p > 0 {
					s.Server.Port = p
				}
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("Logging__Dir")); v != "" {
		s.Logging.Dir = v
	}
	if v := strings.TrimSpace(os.Getenv("Logging__Level")); v != "" {
		s.Logging.Level = v
	}
	if v := os.Getenv("Jwt__SigningKey"); v != "" {
		s.Jwt.SigningKey = v
	}
	if v := strings.TrimSpace(os.Getenv("NativeMemory__GCMemoryLimitBytes")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			s.NativeMemory.GCMemoryLimitBytes = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("NativeMemory__GOGC")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			s.NativeMemory.GOGC = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("NativeMemory__FreeOSMemoryIdleSeconds")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			s.NativeMemory.FreeOSMemoryIdleSeconds = n
		}
	}
}

// ListenAddr 解析监听地址。
func (s *Settings) ListenAddr() string {
	return s.Server.Bind + ":" + strconv.Itoa(s.Server.Port)
}
