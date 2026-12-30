package config

import (
	"os"
	"strings"
	"sync"
	"time"
)

// Version / BuildTime 可由 -ldflags 注入（见根目录 build-go.ps1 及通用发版工具配置）。
// 后续升版直接修改此处 DefaultVersion（或由通用发版工具同步回写），仅保留纯版本号，不附加 git SHA 后缀。
const DefaultVersion = "2.2.6"

var (
	Version   = DefaultVersion
	BuildTime = ""
)

var (
	resolvedBuildTimeOnce sync.Once
	resolvedBuildTime     string
)

// EffectiveVersion 返回规范化版本号（去除意外的 v 前缀及构建元数据）。
func EffectiveVersion() string {
	v := strings.TrimSpace(Version)
	v = strings.TrimPrefix(v, "v")
	if v == "" || strings.EqualFold(v, "dev") {
		return DefaultVersion
	}
	return v
}

// EffectiveBuildTime 返回 ISO-8601 UTC 编译时间；未通过 -ldflags 注入时回退到当前可执行文件修改时间，避免前端显示 Build dev。
func EffectiveBuildTime() string {
	bt := strings.TrimSpace(BuildTime)
	if bt != "" && !strings.EqualFold(bt, "dev") {
		return bt
	}
	resolvedBuildTimeOnce.Do(func() {
		if exe, err := os.Executable(); err == nil {
			if st, err := os.Stat(exe); err == nil {
				resolvedBuildTime = st.ModTime().UTC().Format(time.RFC3339)
				return
			}
		}
		resolvedBuildTime = time.Now().UTC().Format(time.RFC3339)
	})
	return resolvedBuildTime
}
