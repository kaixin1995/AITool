package sitequota

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func TestDeepSeekParserAndCustomBalanceExpression(t *testing.T) {
	raw := `{"is_available":true,"balance_infos":[{"currency":"CNY","total_balance":"110.50","granted_balance":"10.50","topped_up_balance":"100.00"}]}`
	bals, errMsg := ParseDeepSeekBalance(raw)
	if errMsg != "" || len(bals) != 1 || bals[0].Currency != "CNY" || bals[0].TotalBalance != 110.5 {
		t.Fatalf("ParseDeepSeekBalance got %+v err=%q", bals, errMsg)
	}

	val, err := EvaluateBalanceExpression("$.data.quota / 500000 + $data.bonus[0].amt", `{"data":{"quota":"2500000"},"bonus":[{"amt":"1.5"}]}`)
	if err != nil || val != 6.5 {
		t.Fatalf("EvaluateBalanceExpression got val=%v err=%v", val, err)
	}
	if _, err := EvaluateBalanceExpression("10 / 0", `{}`); err == nil {
		t.Fatalf("expected divide-by-zero error")
	}
	if _, err := EvaluateBalanceExpression("$.missing", `{}`); err == nil {
		t.Fatalf("expected missing path error")
	}
}

func TestSiteQuotaServiceOverviewAndRefresh(t *testing.T) {
	ctx := context.Background()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "sq.db"), nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatalf("init db: %v", err)
	}

	// Fake upstream custom-balance server (alternates ok vs 401 by header).
	customSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer bad-key-12345" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"bad key"}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":{"remain":"1234500"}}`))
	}))
	defer customSrv.Close()

	now := time.Now().UTC().Format("2006-01-02 15:04:05")
	cfgJSON, _ := json.Marshal(map[string]string{
		"url":        customSrv.URL + "/api/user/self",
		"method":     "GET",
		"expression": "$.data.remain / 500000",
		"currency":   "USD",
	})

	// Seed 2 sites: one matching DeepSeek, one overriding Zhipu URL with CustomBalanceJson!
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation, QuotaBalanceJson)
		 VALUES('site-ds','DeepSeek Official','https://api.deepseek.com/v1','standard-root','sk-ds-primary-9999','openai',1,0,0,1,?,'default',NULL)`, now); err != nil {
		t.Fatalf("seed site-ds: %v", err)
	}
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO SiteKeys(Id, SiteId, KeyValue, Priority, IsEnabled, CreatedAt) VALUES('key-ds-1','site-ds','sk-ds-primary-9999',0,1,?)`, now); err != nil {
		t.Fatalf("seed key-ds-1: %v", err)
	}

	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO Sites(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation, QuotaBalanceJson)
		 VALUES('site-cb','Panel With Zhipu URL','https://open.bigmodel.cn/api/paas/v4','standard-root','sk-good','openai',1,0,0,1,?,'default',?)`, now, string(cfgJSON)); err != nil {
		t.Fatalf("seed site-cb: %v", err)
	}
	if _, err := b.Writer().ExecContext(ctx,
		`INSERT INTO SiteKeys(Id, SiteId, KeyValue, Priority, IsEnabled, CreatedAt) VALUES('key-cb-1','site-cb','good-key-123456',0,1,?),('key-cb-2','site-cb','bad-key-12345',1,1,?)`, now, now); err != nil {
		t.Fatalf("seed custom keys: %v", err)
	}

	svc := NewService(Deps{Writer: b.Writer(), Reader: b.Reader()})

	overview, err := svc.GetOverviewDTOs(ctx)
	if err != nil || len(overview) != 2 {
		t.Fatalf("expected 2 quota sites in overview, got %+v err=%v", overview, err)
	}

	refreshed, found, err := svc.RefreshSiteDTO(ctx, "site-cb")
	if err != nil || !found || refreshed == nil {
		t.Fatalf("RefreshSiteDTO failed: found=%v err=%v", found, err)
	}
	if refreshed.ProviderKey != "custom-balance" {
		t.Fatalf("custom-balance must take priority over domain match, got %s", refreshed.ProviderKey)
	}
	if len(refreshed.Keys) != 2 {
		t.Fatalf("expected 2 keys, got %d", len(refreshed.Keys))
	}
	if refreshed.Keys[0].Status != "ok" || len(refreshed.Keys[0].Balances) != 1 || refreshed.Keys[0].Balances[0].TotalBalance != 2.469 {
		t.Fatalf("key 0 unexpected: %+v", refreshed.Keys[0])
	}
	if refreshed.Keys[1].Status != "invalid_credential" {
		t.Fatalf("key 1 want invalid_credential, got %+v", refreshed.Keys[1])
	}
}
