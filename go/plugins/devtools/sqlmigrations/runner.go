// Package sqlmigrations 实现服务器本地 SQL 迁移脚本安全列表与事务执行插件（G9.2 devtools.sqlmigrations）。
package sqlmigrations

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const (
	AdminPrefix       = "/api/admin/sql-migrations"
	PluginID          = "aitool.devtools.sqlmigrations"
	maxFileBytes      = 1024 * 1024
	maxStatementCount = 500
	maxPreviewRunes   = 64 * 1024
)

var (
	errNotFound = errors.New("script_not_found")
	errRejected = errors.New("execution_rejected")
)

// ExecutionResult 一次迁移脚本执行结果（含试运行）。
type ExecutionResult struct {
	FileName       string  `json:"fileName"`
	FileHash       string  `json:"fileHash"`
	DryRun         bool    `json:"dryRun"`
	Success        bool    `json:"success"`
	StatementCount int     `json:"statementCount"`
	RowsAffected   int     `json:"rowsAffected"`
	DurationMs     int64   `json:"durationMs"`
	ErrorMessage   *string `json:"errorMessage"`
}

// ScriptInfo 脚本目录条目及历史执行摘要。
type ScriptInfo struct {
	FileName          string         `json:"fileName"`
	SizeBytes         int64          `json:"sizeBytes"`
	FileHash          string         `json:"fileHash"`
	ContentPreview    string         `json:"contentPreview"`
	ContentTruncated  bool           `json:"contentTruncated"`
	TotalExecutions   int            `json:"totalExecutions"`
	SuccessExecutions int            `json:"successExecutions"`
	LastExecutedAt    *domain.DbTime `json:"lastExecutedAt"`
	LastSuccess       *bool          `json:"lastSuccess"`
	LastDryRun        bool           `json:"lastDryRun"`
	LastErrorMessage  *string        `json:"lastErrorMessage"`
}

// PasswordVerifier 验证管理员密码端口（适配 crypto.LocalAuthSettings + crypto.VerifyPassword）。
type PasswordVerifier func(password string) bool

// Runner 安全 SQL 脚本列出与单事务串行执行器。
type Runner struct {
	ScriptsDir  string
	Reader      *sql.DB
	Writer      *sql.DB
	VerifyPass  PasswordVerifier
	RateLimiter *crypto.LoginRateLimitService
	Logger      *slog.Logger
	execMu      sync.Mutex
	Now         func() time.Time
}

func (r *Runner) nowUTC() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

// ListScripts 列出目录下全部 .sql 脚本及其历史执行审计统计。
func (r *Runner) ListScripts(ctx context.Context) ([]ScriptInfo, error) {
	if r.ScriptsDir == "" {
		return []ScriptInfo{}, nil
	}
	if _, err := os.Stat(r.ScriptsDir); os.IsNotExist(err) {
		return []ScriptInfo{}, nil
	}
	matches, err := filepath.Glob(filepath.Join(r.ScriptsDir, "*.sql"))
	if err != nil {
		return nil, err
	}
	sort.Slice(matches, func(i, j int) bool { return strings.ToLower(matches[i]) < strings.ToLower(matches[j]) })

	histMap := make(map[string][]domain.SqlMigrationExecution)
	if r.Reader != nil {
		var histories []domain.SqlMigrationExecution
		if storage.QueryAll(ctx, r.Reader, &histories, `1=1 ORDER BY ExecutedAt DESC`) == nil {
			for _, h := range histories {
				k := strings.ToLower(h.FileName)
				histMap[k] = append(histMap[k], h)
			}
		}
	}

	out := make([]ScriptInfo, 0, len(matches))
	for _, full := range matches {
		info, err := os.Stat(full)
		if err != nil || info.IsDir() {
			continue
		}
		fn := filepath.Base(full)
		hist := histMap[strings.ToLower(fn)]
		var totalExec, sucExec int
		var lastAt *domain.DbTime
		var lastSuc *bool
		var lastDry bool
		var lastErr *string
		if len(hist) > 0 {
			totalExec = len(hist)
			for _, h := range hist {
				if h.Success && !h.DryRun {
					sucExec++
				}
			}
			at := hist[0].ExecutedAt
			s := hist[0].Success
			lastAt = &at
			lastSuc = &s
			lastDry = hist[0].DryRun
			lastErr = hist[0].ErrorMessage
		}

		var preview, hash string
		var truncated bool
		if info.Size() > maxFileBytes {
			truncated = true
		} else {
			b, rerr := os.ReadFile(full)
			if rerr == nil {
				content := string(b)
				runes := []rune(content)
				if len(runes) > maxPreviewRunes {
					preview = string(runes[:maxPreviewRunes])
					truncated = true
				} else {
					preview = content
				}
				sum := sha256.Sum256(b)
				hash = strings.ToUpper(hex.EncodeToString(sum[:]))
			}
		}

		out = append(out, ScriptInfo{
			FileName:          fn,
			SizeBytes:         info.Size(),
			FileHash:          hash,
			ContentPreview:    preview,
			ContentTruncated:  truncated,
			TotalExecutions:   totalExec,
			SuccessExecutions: sucExec,
			LastExecutedAt:    lastAt,
			LastSuccess:       lastSuc,
			LastDryRun:        lastDry,
			LastErrorMessage:  lastErr,
		})
	}
	return out, nil
}

// Execute 执行或试运行本地脚本（密码校验 + 限流锁 + 单脚本串行锁 + 全量事务 + 审计写库）。
func (r *Runner) Execute(ctx context.Context, fileName, password string, dryRun bool, operatorIP string) (ExecutionResult, error) {
	if strings.TrimSpace(fileName) == "" ||
		strings.ContainsAny(fileName, `/\`) ||
		strings.Contains(fileName, "..") ||
		filepath.Base(fileName) != fileName {
		return ExecutionResult{}, fmt.Errorf("%w: 脚本不存在：%s", errNotFound, fileName)
	}

	rateKey := strings.TrimSpace(operatorIP)
	if rateKey == "" {
		rateKey = "unknown"
	}
	if r.RateLimiter != nil {
		if locked := r.RateLimiter.CheckLocked(rateKey); locked != nil {
			return ExecutionResult{}, fmt.Errorf("%w: 尝试次数过多已被锁定，请约 %d 秒后再试", errRejected, *locked)
		}
	}
	if r.VerifyPass == nil || !r.VerifyPass(password) {
		if r.RateLimiter != nil {
			r.RateLimiter.RecordFailure(rateKey)
		}
		return ExecutionResult{}, fmt.Errorf("%w: 管理员密码校验失败，已拒绝执行", errRejected)
	}
	if r.RateLimiter != nil {
		r.RateLimiter.RecordSuccess(rateKey)
	}

	r.execMu.Lock()
	defer r.execMu.Unlock()

	if r.ScriptsDir == "" {
		return ExecutionResult{}, fmt.Errorf("%w: 脚本不存在：%s", errNotFound, fileName)
	}
	target := filepath.Join(r.ScriptsDir, fileName)
	info, err := os.Stat(target)
	if err != nil || info.IsDir() {
		return ExecutionResult{}, fmt.Errorf("%w: 脚本不存在：%s", errNotFound, fileName)
	}
	if info.Size() > maxFileBytes {
		return ExecutionResult{}, fmt.Errorf("%w: 脚本文件超过 %d KB 上限，拒绝执行", errRejected, maxFileBytes/1024)
	}

	b, err := os.ReadFile(target)
	if err != nil {
		return ExecutionResult{}, fmt.Errorf("%w: %v", errRejected, err)
	}
	content := strings.TrimPrefix(string(b), "\uFEFF")
	sum := sha256.Sum256([]byte(content))
	fileHash := strings.ToUpper(hex.EncodeToString(sum[:]))

	stmts := SplitStatements(content)
	if len(stmts) == 0 {
		return ExecutionResult{}, fmt.Errorf("%w: 脚本不包含任何可执行语句", errRejected)
	}
	if len(stmts) > maxStatementCount {
		return ExecutionResult{}, fmt.Errorf("%w: 脚本拆分出 %d 条语句，超过 %d 条上限", errRejected, len(stmts), maxStatementCount)
	}

	res := r.runInTx(ctx, fileName, fileHash, stmts, dryRun)
	if r.Writer != nil {
		var ipPtr *string
		if strings.TrimSpace(operatorIP) != "" {
			s := operatorIP
			ipPtr = &s
		}
		_ = storage.Insert(context.Background(), r.Writer, &domain.SqlMigrationExecution{
			Id:             newGUID(),
			FileName:       fileName,
			FileHash:       fileHash,
			DryRun:         dryRun,
			Success:        res.Success,
			RowsAffected:   res.RowsAffected,
			StatementCount: res.StatementCount,
			DurationMs:     int(res.DurationMs),
			ErrorMessage:   res.ErrorMessage,
			OperatorIp:     ipPtr,
			ExecutedAt:     domain.NewDbTime(r.nowUTC()),
		})
	}
	return res, nil
}

func (r *Runner) runInTx(ctx context.Context, fileName, fileHash string, stmts []string, dryRun bool) ExecutionResult {
	sw := time.Now()
	if r.Writer == nil {
		msg := "数据库写连接不可用"
		return ExecutionResult{FileName: fileName, FileHash: fileHash, DryRun: dryRun, Success: false, StatementCount: len(stmts), ErrorMessage: &msg}
	}
	tx, err := r.Writer.BeginTx(ctx, nil)
	if err != nil {
		msg := err.Error()
		return ExecutionResult{FileName: fileName, FileHash: fileHash, DryRun: dryRun, Success: false, StatementCount: len(stmts), DurationMs: time.Since(sw).Milliseconds(), ErrorMessage: &msg}
	}
	rowsAffected := 0
	var execErr *string
	for i, stmt := range stmts {
		ar, err := tx.ExecContext(ctx, stmt)
		if err != nil {
			msg := fmt.Sprintf("第 %d 条语句执行失败：%s", i+1, err.Error())
			execErr = &msg
			_ = tx.Rollback()
			break
		}
		if n, nerr := ar.RowsAffected(); nerr == nil {
			rowsAffected += int(n)
		}
	}
	if execErr == nil {
		if dryRun {
			_ = tx.Rollback()
		} else if cerr := tx.Commit(); cerr != nil {
			msg := fmt.Sprintf("事务提交失败：%s", cerr.Error())
			execErr = &msg
		}
	}
	return ExecutionResult{
		FileName:       fileName,
		FileHash:       fileHash,
		DryRun:         dryRun,
		Success:        execErr == nil,
		StatementCount: len(stmts),
		RowsAffected:   rowsAffected,
		DurationMs:     time.Since(sw).Milliseconds(),
		ErrorMessage:   execErr,
	}
}

// SplitStatements 按分号拆分 SQL 脚本，保留 -- 行注释、/* */ 块注释及 '...'/"..."/[...] 转义内部的分号。
func SplitStatements(sqlText string) []string {
	var out []string
	var buf strings.Builder
	i := 0
	n := len(sqlText)

	for i < n {
		c := sqlText[i]
		if c == '-' && i+1 < n && sqlText[i+1] == '-' {
			start := i
			for i < n && sqlText[i] != '\n' {
				i++
			}
			if i < n {
				i++
			}
			buf.WriteString(sqlText[start:i])
			continue
		}
		if c == '/' && i+1 < n && sqlText[i+1] == '*' {
			start := i
			i += 2
			for i < n && !(sqlText[i] == '*' && i+1 < n && sqlText[i+1] == '/') {
				i++
			}
			if i+2 <= n {
				i += 2
			} else {
				i = n
			}
			buf.WriteString(sqlText[start:i])
			continue
		}
		if c == '\'' || c == '"' || c == '[' {
			closer := c
			if c == '[' {
				closer = ']'
			}
			buf.WriteByte(c)
			i++
			for i < n {
				buf.WriteByte(sqlText[i])
				if sqlText[i] == closer {
					if i+1 < n && sqlText[i+1] == closer {
						buf.WriteByte(sqlText[i+1])
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		if c == ';' {
			if txt := strings.TrimSpace(buf.String()); hasExecutableSQL(txt) {
				out = append(out, txt)
			}
			buf.Reset()
			i++
			continue
		}
		buf.WriteByte(c)
		i++
	}
	if txt := strings.TrimSpace(buf.String()); hasExecutableSQL(txt) {
		out = append(out, txt)
	}
	return out
}

func hasExecutableSQL(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	n := len(s)
	for i < n {
		if s[i] == '-' && i+1 < n && s[i+1] == '-' {
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		if s[i] == '/' && i+1 < n && s[i+1] == '*' {
			i += 2
			for i < n && !(s[i] == '*' && i+1 < n && s[i+1] == '/') {
				i++
			}
			if i+2 <= n {
				i += 2
			} else {
				i = n
			}
			continue
		}
		if !unicode.IsSpace(rune(s[i])) {
			return true
		}
		i++
	}
	return false
}

// LocalAuthVerifier 基于 crypto.LocalAuthSettings 与 PBKDF2 校验管理员密码。
func LocalAuthVerifier(auth *crypto.LocalAuthSettings) PasswordVerifier {
	return func(password string) bool {
		if auth == nil || strings.TrimSpace(password) == "" {
			return false
		}
		stored, err := auth.GetPasswordHash()
		if err != nil || stored == "" {
			return false
		}
		return crypto.VerifyPassword(password, stored).OK
	}
}

func newGUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hx := hex.EncodeToString(b[:])
	return hx[0:8] + "-" + hx[8:12] + "-" + hx[12:16] + "-" + hx[16:20] + "-" + hx[20:32]
}
