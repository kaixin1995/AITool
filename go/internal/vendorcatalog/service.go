package vendorcatalog

// 文件服务（对齐 ModelVendorCatalogService：GetOrCreateAsync / SaveAsync / InitializeCatalogAsync / WriteCatalogAsync）。

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// DefaultTemplate .NET 源码模板 model-vendor-catalog.json 的原样副本（39 厂商 / 38 规则，PascalCase）。
// .NET 仅在 ContentRoot ≠ BaseDirectory 且模板存在时用它初始化；Go 额外允许 SetEmbeddedTemplate 兜底。
//
//go:embed model-vendor-catalog.default.json
var DefaultTemplate []byte

// Service 厂商目录文件服务。与定价服务不同：.NET 每次请求都读文件（无缓存）、解析失败直接抛出。
type Service struct {
	catalogPath  string
	templatePath string
	embedded     []byte
}

// New 创建服务。catalogPath 为运行时文件路径；templatePath 为源码模板路径（与运行时文件相同则视为无模板）。
func New(catalogPath, templatePath string) *Service {
	return &Service{catalogPath: catalogPath, templatePath: templatePath}
}

// NewDefault 以「运行目录」创建（运行时文件与模板同目录，等价 .NET 发布后的布局）。
func NewDefault(dir string) *Service {
	return New(filepath.Join(dir, CatalogFileName), filepath.Join(dir, CatalogFileName))
}

// SetEmbeddedTemplate 设置模板文件缺失时的兜底模板（nil 关闭）。
func (s *Service) SetEmbeddedTemplate(data []byte) { s.embedded = data }

// CatalogPath 运行时文件路径。
func (s *Service) CatalogPath() string { return s.catalogPath }

// GetOrCreate 获取厂商目录，不存在（或为空白）时自动初始化并写回；文件存在则解析并规范化（不校验规则引用）。
func (s *Service) GetOrCreate(ctx context.Context) (Catalog, error) {
	if err := ctx.Err(); err != nil {
		return Catalog{}, err
	}
	data, err := os.ReadFile(s.catalogPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return Catalog{}, err
		}
		return s.initialize(ctx)
	}
	if isBlank(data) {
		return s.initialize(ctx)
	}
	c, ok, derr := Decode(data)
	if derr != nil {
		return Catalog{}, derr
	}
	if !ok {
		c = Catalog{}
	}
	return Normalize(c, false)
}

// Save 保存厂商目录（校验规则引用的厂商存在、regex 模式合法）并写回；返回规范化后的目录。
func (s *Service) Save(ctx context.Context, catalog Catalog) (Catalog, error) {
	normalized, err := Normalize(catalog, true)
	if err != nil {
		return Catalog{}, err
	}
	if err := ctx.Err(); err != nil {
		return Catalog{}, err
	}
	return normalized, s.write(normalized)
}

func (s *Service) initialize(ctx context.Context) (Catalog, error) {
	c, err := s.initFromTemplate()
	if err != nil {
		return Catalog{}, err
	}
	if err := ctx.Err(); err != nil {
		return Catalog{}, err
	}
	if werr := s.write(c); werr != nil {
		return Catalog{}, werr
	}
	return c, nil
}

// initFromTemplate 模板路径与运行时文件不同且模板存在 → 用模板；否则空目录（仅「未分类」）或内嵌兜底。
func (s *Service) initFromTemplate() (Catalog, error) {
	runtime, _ := filepath.Abs(s.catalogPath)
	template, _ := filepath.Abs(s.templatePath)
	if s.templatePath != "" && !strings.EqualFold(runtime, template) {
		if data, err := os.ReadFile(s.templatePath); err == nil && !isBlank(data) {
			return normalizeTemplate(data, s.templatePath)
		}
	}
	if s.embedded != nil && !isBlank(s.embedded) {
		return normalizeTemplate(s.embedded, "embedded:model-vendor-catalog.default.json")
	}
	return Normalize(Catalog{}, false)
}

func normalizeTemplate(data []byte, source string) (Catalog, error) {
	c, ok, err := Decode(data)
	if err != nil {
		return Catalog{}, fmt.Errorf("模板 %s: %w", source, err)
	}
	if !ok {
		c = Catalog{}
	}
	n, err := Normalize(c, false)
	if err != nil {
		return Catalog{}, fmt.Errorf("模板 %s: %w", source, err)
	}
	return n, nil
}

// write 写入运行时文件（PascalCase、两空格缩进）。原子替换，避免中途崩溃留下半截文件。
func (s *Service) write(c Catalog) error {
	data, err := MarshalFile(c, "  ")
	if err != nil {
		return err
	}
	tmp := s.catalogPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.catalogPath)
}

func isBlank(data []byte) bool { return strings.TrimSpace(string(data)) == "" }
