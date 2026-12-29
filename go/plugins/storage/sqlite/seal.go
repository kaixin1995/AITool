package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/secretcodec"
)

type secretTableSpec struct {
	table string
	cols  []string
}

var secretTableColumns = []secretTableSpec{
	{table: "Sites", cols: []string{"ApiKey", "ExtraHeadersJson", "EgressProxyUrl"}},
	{table: "SiteKeys", cols: []string{"KeyValue", "EgressProxyUrl"}},
	{table: "ModelLibraryItems", cols: []string{"ExtraHeadersJson"}},
	{table: "SiteModelMappings", cols: []string{"ExtraHeadersJson", "EgressProxyUrl"}},
	{table: "ProxyAccessKeys", cols: []string{"PlainKey"}},
	{table: "CodexAccounts", cols: []string{"AccessToken", "RefreshToken", "IdToken"}},
	{table: "GoogleAccounts", cols: []string{"AccessToken", "RefreshToken"}},
	{table: "KimiAccounts", cols: []string{"AccessToken", "RefreshToken"}},
	{table: "XaiAccounts", cols: []string{"AccessToken", "RefreshToken"}},
	{table: "DeviceOAuthAccounts", cols: []string{"AccessToken", "RefreshToken", "ExtraJson"}},
	{table: "ClientSyncClients", cols: []string{"SigningSecret"}},
}

// SealPlaintextSecrets 扫描全部敏感表/列，将未加密的历史明文使用确定性 SIV 加密写回；
// 只要发生过加密写回或指定 forceVacuum，即执行 WAL checkpoint(TRUNCATE) + VACUUM 彻底清除磁盘残留明文页。
func (b *Backend) SealPlaintextSecrets(ctx context.Context, codec secretcodec.SecretCodec, forceVacuum bool) (int, int, error) {
	if b == nil || b.writer == nil || codec == nil {
		return 0, 0, nil
	}
	rawCtx := secretcodec.WithRawRead(ctx)

	tx, err := b.writer.BeginTx(rawCtx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("sqlite: 启动敏感字段加固事务失败: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	sealedRows := 0
	sealedFields := 0

	for _, spec := range secretTableColumns {
		quotedCols := make([]string, len(spec.cols))
		for i, c := range spec.cols {
			quotedCols[i] = `"` + c + `"`
		}
		selectSQL := fmt.Sprintf(`SELECT rowid, %s FROM "%s"`, strings.Join(quotedCols, ", "), spec.table)
		rows, qerr := tx.QueryContext(rawCtx, selectSQL)
		if qerr != nil {
			return 0, 0, fmt.Errorf("sqlite: 扫描表 %s 敏感字段失败: %w", spec.table, qerr)
		}

		type pendingUpdate struct {
			rowid  int64
			values []any
		}
		var updates []pendingUpdate

		for rows.Next() {
			var rowid int64
			vals := make([]sql.NullString, len(spec.cols))
			scanArgs := make([]any, 1+len(spec.cols))
			scanArgs[0] = &rowid
			for i := range vals {
				scanArgs[i+1] = &vals[i]
			}
			if serr := rows.Scan(scanArgs...); serr != nil {
				_ = rows.Close()
				return 0, 0, fmt.Errorf("sqlite: 读取表 %s 行失败: %w", spec.table, serr)
			}

			dirty := false
			nextVals := make([]any, len(spec.cols))
			for i, ns := range vals {
				if !ns.Valid {
					nextVals[i] = nil
					continue
				}
				if ns.String == "" || strings.HasPrefix(ns.String, secretcodec.DBSecretPrefix) {
					nextVals[i] = ns.String
					continue
				}
				nextVals[i] = codec.SealDBSecret(ns.String)
				dirty = true
				sealedFields++
			}
			if dirty {
				updates = append(updates, pendingUpdate{rowid: rowid, values: nextVals})
			}
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return 0, 0, fmt.Errorf("sqlite: 遍历表 %s 失败: %w", spec.table, rerr)
		}
		_ = rows.Close()

		if len(updates) == 0 {
			continue
		}
		setClauses := make([]string, len(spec.cols))
		for i, c := range spec.cols {
			setClauses[i] = fmt.Sprintf(`"%s" = ?`, c)
		}
		updateSQL := fmt.Sprintf(`UPDATE "%s" SET %s WHERE rowid = ?`, spec.table, strings.Join(setClauses, ", "))
		stmt, perr := tx.PrepareContext(rawCtx, updateSQL)
		if perr != nil {
			return 0, 0, fmt.Errorf("sqlite: 准备更新表 %s 失败: %w", spec.table, perr)
		}
		for _, u := range updates {
			args := append(u.values, u.rowid)
			if _, uerr := stmt.ExecContext(rawCtx, args...); uerr != nil {
				_ = stmt.Close()
				return 0, 0, fmt.Errorf("sqlite: 加密写回表 %s rowid=%d 失败: %w", spec.table, u.rowid, uerr)
			}
			sealedRows++
		}
		_ = stmt.Close()
	}

	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("sqlite: 提交敏感字段加密事务失败: %w", err)
	}
	committed = true

	vacuumed := false
	if sealedRows > 0 || forceVacuum {
		if _, err := b.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			return sealedRows, sealedFields, fmt.Errorf("sqlite: WAL 截断失败: %w", err)
		}
		if _, err := b.writer.ExecContext(ctx, "VACUUM"); err != nil {
			return sealedRows, sealedFields, fmt.Errorf("sqlite: VACUUM 清理历史明文页失败: %w", err)
		}
		if _, err := b.writer.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			return sealedRows, sealedFields, fmt.Errorf("sqlite: VACUUM 后 WAL 截断失败: %w", err)
		}
		vacuumed = true
	}

	if b.logger != nil && (sealedRows > 0 || vacuumed) {
		b.logger.Info("数据库敏感字段加密加固完成",
			"sealedRows", sealedRows,
			"sealedFields", sealedFields,
			"vacuumed", vacuumed,
		)
	}
	return sealedRows, sealedFields, nil
}
