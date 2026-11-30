package config

// Version / BuildTime 由 -ldflags 注入（build-go.ps1）；
// 本地裸 go build 时为 dev 占位（对齐 .NET AppVersionInfo 语义）。
var (
	Version   = "dev"
	BuildTime = "dev"
)
