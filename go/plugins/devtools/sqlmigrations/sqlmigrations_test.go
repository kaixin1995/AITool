package sqlmigrations

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func TestSqlMigrationSplitDryRunCommitAndPasswordGuard(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	b, err := sqlite.Open(filepath.Join(tmp, "mig.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	_, _ = b.Writer().ExecContext(ctx, `UPDATE SystemRuntimeSettings SET DeveloperFeaturesEnabled=1, DeveloperSqlMigrationsEnabled=1 WHERE Id=1`)

	scriptsDir := filepath.Join(tmp, "sql-migrations")
	_ = os.MkdirAll(scriptsDir, 0o755)
	sqlContent := "-- heading comment; ignore me\nCREATE TABLE IF NOT EXISTS _TestMig(K TEXT PRIMARY KEY, V TEXT);\nINSERT INTO _TestMig(K, V) VALUES('a', 'semi;colon');"
	_ = os.WriteFile(filepath.Join(scriptsDir, "001_init.sql"), []byte(sqlContent), 0o644)

	stmts := SplitStatements(sqlContent)
	if len(stmts) != 2 {
		t.Fatalf("expected 2 statements, got %d: %#v", len(stmts), stmts)
	}

	authFile := crypto.NewLocalAuthSettings(filepath.Join(tmp, ".aitool-auth.json"))
	if ok, serr := authFile.TrySetInitialPassword("SuperPass123!"); !ok || serr != nil {
		t.Fatalf("seed password: ok=%v err=%v", ok, serr)
	}

	p := NewPlugin(Deps{
		ScriptsDir: scriptsDir,
		Reader:     b.Reader(),
		Writer:     b.Writer(),
		Metadata:   metadata.NewCache(b.Reader(), nil),
		VerifyPass: LocalAuthVerifier(authFile),
	})
	r := chi.NewRouter()
	r.Route(AdminPrefix, p.admin.Mount)

	// 1. List scripts
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminPrefix+"/", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "001_init.sql") {
		t.Fatalf("list failed: %d %s", w.Code, w.Body.String())
	}

	// 2. Wrong password rejected without writing audit
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/001_init.sql/execute", strings.NewReader(`{"password":"wrong","dryRun":true}`)))
	if w.Code != 400 || !strings.Contains(w.Body.String(), "管理员密码校验失败") {
		t.Fatalf("expected password rejection, got %d %s", w.Code, w.Body.String())
	}

	// 3. Dry run rolls back DDL/DML changes
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/001_init.sql/execute", strings.NewReader(`{"password":"SuperPass123!","dryRun":true}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"dryRun":true`) || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("dry-run failed: %d %s", w.Code, w.Body.String())
	}
	var cnt int
	if err := b.Reader().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name='_TestMig'`).Scan(&cnt); err != nil || cnt != 0 {
		t.Fatalf("dry-run should have rolled back _TestMig table, cnt=%d err=%v", cnt, err)
	}

	// 4. Real commit persists table + writes SqlMigrationExecutions audit
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/001_init.sql/execute", strings.NewReader(`{"password":"SuperPass123!","dryRun":false}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"dryRun":false`) {
		t.Fatalf("commit failed: %d %s", w.Code, w.Body.String())
	}
	var val string
	if err := b.Reader().QueryRow(`SELECT V FROM _TestMig WHERE K='a'`).Scan(&val); err != nil || val != "semi;colon" {
		t.Fatalf("committed row mismatch: val=%q err=%v", val, err)
	}
	var logs []domain.SqlMigrationExecution
	_ = storage.QueryAll(ctx, b.Reader(), &logs, ``)
	if len(logs) != 2 {
		b, _ := json.Marshal(logs)
		t.Fatalf("expected 2 audit rows (1 dry-run + 1 commit), got %d: %s", len(logs), b)
	}
}
