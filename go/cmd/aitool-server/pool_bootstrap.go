//go:build !minimal_gateway

package main

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	admincore "github.com/kaixin1995/AITool/go/plugins/admin/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/codex"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/google"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/kimi"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/xai"
	devicehost "github.com/kaixin1995/AITool/go/plugins/oauth/device/host"
	"github.com/kaixin1995/AITool/go/plugins/pools"
)

type hostPoolModelBootstrapper struct {
	reader    *sql.DB
	codexP    *codex.Plugin
	googleP   *google.Plugin
	kimiP     *kimi.Plugin
	xaiP      *xai.Plugin
	deviceP   *devicehost.Plugin
	adminCore *admincore.Plugin
	logger    *slog.Logger
}

func (b *hostPoolModelBootstrapper) BootstrapMissingMappings(ctx context.Context) (pools.BootstrapReport, error) {
	rep := pools.BootstrapReport{Warnings: []string{}}
	if b == nil || b.reader == nil {
		return rep, nil
	}

	mappedSites := map[string]bool{}
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, b.reader, &mappings, `IsEnabled = 1`); err != nil {
		return rep, err
	}
	for _, mp := range mappings {
		if strings.TrimSpace(mp.RemoteModelName) != "" {
			mappedSites[strings.ToLower(mp.SiteId)] = true
		}
	}

	recordWarn := func(msg string) {
		msg = strings.TrimSpace(msg)
		if msg != "" {
			rep.Warnings = append(rep.Warnings, msg)
		}
	}

	// 1. Codex OAuth 账号
	if b.codexP != nil {
		var list []domain.CodexAccount
		if err := storage.QueryAll(ctx, b.reader, &list, `IsEnabled = 1`); err == nil {
			for _, acct := range list {
				if ctx.Err() != nil {
					return rep, ctx.Err()
				}
				if mappedSites[strings.ToLower(acct.LinkedSiteId)] {
					continue
				}
				n, warn, err := b.codexP.BootstrapAccountModels(ctx, acct.Id)
				recordWarn(warn)
				if err != nil {
					if ctx.Err() != nil {
						return rep, ctx.Err()
					}
					recordWarn(fmt.Sprintf("Codex 账号「%s」自动补齐模型失败：%v", acct.DisplayName, err))
					continue
				}
				if n > 0 {
					rep.BootstrappedAccounts++
					rep.ImportedModels += n
					mappedSites[strings.ToLower(acct.LinkedSiteId)] = true
				}
			}
		}
	}

	// 2. Google / Antigravity OAuth 账号
	if b.googleP != nil {
		var list []domain.GoogleAccount
		if err := storage.QueryAll(ctx, b.reader, &list, `IsEnabled = 1`); err == nil {
			for _, acct := range list {
				if ctx.Err() != nil {
					return rep, ctx.Err()
				}
				if mappedSites[strings.ToLower(acct.LinkedSiteId)] {
					continue
				}
				n, warn, err := b.googleP.BootstrapAccountModels(ctx, acct.Id)
				recordWarn(warn)
				if err != nil {
					if ctx.Err() != nil {
						return rep, ctx.Err()
					}
					recordWarn(fmt.Sprintf("Antigravity 账号「%s」自动补齐模型失败：%v", acct.DisplayName, err))
					continue
				}
				if n > 0 {
					rep.BootstrappedAccounts++
					rep.ImportedModels += n
					mappedSites[strings.ToLower(acct.LinkedSiteId)] = true
				}
			}
		}
	}

	// 3. Kimi OAuth 账号
	if b.kimiP != nil {
		var list []domain.KimiAccount
		if err := storage.QueryAll(ctx, b.reader, &list, `IsDeleted = 0 AND IsEnabled = 1`); err == nil {
			for _, acct := range list {
				if ctx.Err() != nil {
					return rep, ctx.Err()
				}
				if mappedSites[strings.ToLower(acct.LinkedSiteId)] {
					continue
				}
				n, warn, err := b.kimiP.BootstrapAccountModels(ctx, acct.Id)
				recordWarn(warn)
				if err != nil {
					if ctx.Err() != nil {
						return rep, ctx.Err()
					}
					recordWarn(fmt.Sprintf("Kimi 账号「%s」自动补齐模型失败：%v", acct.DisplayName, err))
					continue
				}
				if n > 0 {
					rep.BootstrappedAccounts++
					rep.ImportedModels += n
					mappedSites[strings.ToLower(acct.LinkedSiteId)] = true
				}
			}
		}
	}

	// 4. xAI OAuth 账号
	if b.xaiP != nil {
		var list []domain.XaiAccount
		if err := storage.QueryAll(ctx, b.reader, &list, `IsDeleted = 0 AND IsEnabled = 1`); err == nil {
			for _, acct := range list {
				if ctx.Err() != nil {
					return rep, ctx.Err()
				}
				if mappedSites[strings.ToLower(acct.LinkedSiteId)] {
					continue
				}
				n, warn, err := b.xaiP.BootstrapAccountModels(ctx, acct.Id)
				recordWarn(warn)
				if err != nil {
					if ctx.Err() != nil {
						return rep, ctx.Err()
					}
					recordWarn(fmt.Sprintf("xAI 账号「%s」自动补齐模型失败：%v", acct.DisplayName, err))
					continue
				}
				if n > 0 {
					rep.BootstrappedAccounts++
					rep.ImportedModels += n
					mappedSites[strings.ToLower(acct.LinkedSiteId)] = true
				}
			}
		}
	}

	// 5. Device OAuth 账号
	if b.deviceP != nil {
		var list []domain.DeviceOAuthAccount
		if err := storage.QueryAll(ctx, b.reader, &list, `IsDeleted = 0 AND IsEnabled = 1`); err == nil {
			for _, acct := range list {
				if ctx.Err() != nil {
					return rep, ctx.Err()
				}
				if mappedSites[strings.ToLower(acct.LinkedSiteId)] {
					continue
				}
				n, warn, err := b.deviceP.BootstrapAccountModels(ctx, acct.Id)
				recordWarn(warn)
				if err != nil {
					if ctx.Err() != nil {
						return rep, ctx.Err()
					}
					recordWarn(fmt.Sprintf("%s 账号「%s」自动补齐模型失败：%v", acct.VendorKey, acct.DisplayName, err))
					continue
				}
				if n > 0 {
					rep.BootstrappedAccounts++
					rep.ImportedModels += n
					mappedSites[strings.ToLower(acct.LinkedSiteId)] = true
				}
			}
		}
	}

	// 6. 普通自建/中转站点
	if b.adminCore != nil {
		var sites []domain.Site
		if err := storage.QueryAll(ctx, b.reader, &sites, `IsEnabled = 1 AND (ManagedSource IS NULL OR TRIM(ManagedSource) = '') ORDER BY Name ASC`); err == nil {
			for _, st := range sites {
				if ctx.Err() != nil {
					return rep, ctx.Err()
				}
				if mappedSites[strings.ToLower(st.Id)] {
					continue
				}
				n, err := b.adminCore.BootstrapSiteModels(ctx, st.Id)
				if err != nil {
					if ctx.Err() != nil {
						return rep, ctx.Err()
					}
					recordWarn(fmt.Sprintf("站点「%s」自动拉取模型失败：%v（可在站点管理中手动配置模型映射）", st.Name, err))
					continue
				}
				if n > 0 {
					rep.BootstrappedSites++
					rep.ImportedModels += n
					mappedSites[strings.ToLower(st.Id)] = true
				}
			}
		}
	}

	if b.logger != nil && (rep.BootstrappedAccounts > 0 || rep.BootstrappedSites > 0) {
		b.logger.Info("号池一键自动补齐缺失模型映射完成",
			"accounts", rep.BootstrappedAccounts,
			"sites", rep.BootstrappedSites,
			"importedModels", rep.ImportedModels,
			"warnings", len(rep.Warnings))
	}
	return rep, nil
}

func makePoolVendorResolver(vendorSvc *vendorcatalog.Service) pools.VendorResolver {
	if vendorSvc == nil {
		return nil
	}
	return func(modelName string) string {
		cat, err := vendorSvc.GetOrCreate(context.Background())
		if err != nil {
			return vendorcatalog.UncategorizedVendorName
		}
		def, err := vendorcatalog.NewResolver(cat).Resolve(modelName)
		if err != nil {
			return vendorcatalog.UncategorizedVendorName
		}
		return def.VendorName
	}
}
