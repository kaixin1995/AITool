// Package storage 轻量 db-tag 反射行映射（SqlSugar-lite）：
// 实体 `db:"ColumnName"` 标签 ↔ SQL 列；`dbpk:"1"` 标记主键列。
// 仅用于管理面/批量面查询写入；热路径高频 SQL 仍可手写（本包零强制）。
package storage

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strings"
	"sync"
)

// TableNameer 实体表名接口。
type TableNameer interface{ TableName() string }

type typeMeta struct {
	cols   []string // 按字段顺序的列名
	pkCols []string // 主键列
	fields []reflect.StructField
	byCol  map[string]int
}

var metaCache sync.Map // reflect.Type → *typeMeta

func metaOf(t reflect.Type) *typeMeta {
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if v, ok := metaCache.Load(t); ok {
		return v.(*typeMeta)
	}
	m := &typeMeta{byCol: map[string]int{}}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("db")
		if tag == "" || tag == "-" {
			continue
		}
		m.cols = append(m.cols, tag)
		m.fields = append(m.fields, f)
		m.byCol[tag] = len(m.cols) - 1
		if f.Tag.Get("dbpk") == "1" {
			m.pkCols = append(m.pkCols, tag)
		}
	}
	metaCache.Store(t, m)
	return m
}

// DBTX 数据库执行接口（*sql.DB / *sql.Tx / *sql.Conn 均满足）。
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Insert 生成并执行 INSERT（全字段；nil 指针 → NULL）。
func Insert(ctx context.Context, db DBTX, entity any) error {
	m, rv := metaAndValue(entity)
	table := tableOf(entity)
	placeholders := make([]string, len(m.cols))
	for i := range placeholders {
		placeholders[i] = "?"
	}
	q := fmt.Sprintf(`INSERT INTO "%s" (%s) VALUES (%s)`,
		table, joinQuoted(m.cols), strings.Join(placeholders, ","))
	args := make([]any, len(m.cols))
	for i, f := range m.fields {
		args[i] = normalize(rv.Elem().FieldByIndex(f.Index).Interface())
	}
	_, err := db.ExecContext(ctx, q, args...)
	return err
}

// Update 按 WHERE 条件全列更新（不含 WHERE 中的列也一并 SET——对齐 SqlSugar Updateable 全量语义）。
func Update(ctx context.Context, db DBTX, entity any, whereSQL string, args ...any) error {
	m := metaOf(typeOf(entity))
	table := tableOf(entity)
	sets := make([]string, len(m.cols))
	uargs := make([]any, 0, len(m.cols)+len(args))
	for i, f := range m.fields {
		sets[i] = fmt.Sprintf(`"%s" = ?`, m.cols[i])
		uargs = append(uargs, normalize(reflect.ValueOf(entity).Elem().FieldByIndex(f.Index).Interface()))
	}
	uargs = append(uargs, args...)
	q := fmt.Sprintf(`UPDATE "%s" SET %s WHERE %s`, table, strings.Join(sets, ", "), whereSQL)
	_, err := db.ExecContext(ctx, q, uargs...)
	return err
}

// Delete 按 WHERE 删除。
func Delete(ctx context.Context, db DBTX, entity any, whereSQL string, args ...any) (int64, error) {
	q := fmt.Sprintf(`DELETE FROM "%s" WHERE %s`, tableOf(entity), whereSQL)
	res, err := db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// QueryAll 查询列表到 []T（dest 须为指针切片）。
func QueryAll(ctx context.Context, db DBTX, dest any, whereSQL string, args ...any) error {
	sliceVal := reflect.ValueOf(dest).Elem()
	elemT := sliceVal.Type().Elem()
	m := metaOf(elemT)
	q := fmt.Sprintf(`SELECT %s FROM "%s"`, joinQuoted(m.cols), tableOf(reflect.New(elemT).Interface()))
	if whereSQL != "" {
		q += " WHERE " + whereSQL
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		item := reflect.New(elemT)
		if err := scanInto(rows, item.Elem(), m); err != nil {
			return err
		}
		sliceVal.Set(reflect.Append(sliceVal, item.Elem()))
	}
	return rows.Err()
}

// QueryFirst 查询单行；无行返回 false,nil。dest 为 *T（结构体指针）。
func QueryFirst(ctx context.Context, db DBTX, dest any, whereSQL string, args ...any) (bool, error) {
	structVal := reflect.ValueOf(dest).Elem()
	elemT := structVal.Type()
	m := metaOf(elemT)
	q := fmt.Sprintf(`SELECT %s FROM "%s"`, joinQuoted(m.cols), tableOf(reflect.New(elemT).Interface()))
	if whereSQL != "" {
		q += " WHERE " + whereSQL
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return false, rows.Err()
	}
	if err := scanInto(rows, structVal, m); err != nil {
		return false, err
	}
	return true, nil
}

// Count 计数。
func Count(ctx context.Context, db DBTX, entity any, whereSQL string, args ...any) (int, error) {
	q := fmt.Sprintf(`SELECT COUNT(*) FROM "%s"`, tableOf(entity))
	if whereSQL != "" {
		q += " WHERE " + whereSQL
	}
	var n int
	err := db.QueryRowContext(ctx, q, args...).Scan(&n)
	return n, err
}

// ---- 内部 ----

func typeOf(entity any) reflect.Type {
	t := reflect.TypeOf(entity)
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t
}

func metaAndValue(entity any) (*typeMeta, reflect.Value) {
	rv := reflect.ValueOf(entity)
	if rv.Kind() != reflect.Ptr || rv.IsNil() {
		panic("storage: 实体必须为非 nil 指针")
	}
	return metaOf(rv.Type().Elem()), rv
}

func tableOf(entity any) string {
	if tn, ok := entity.(TableNameer); ok {
		return tn.TableName()
	}
	// 指针接收者检查
	rv := reflect.ValueOf(entity)
	if rv.Kind() == reflect.Ptr && !rv.IsNil() {
		if m := rv.MethodByName("TableName"); m.IsValid() {
			out := m.Call(nil)
			if len(out) == 1 && out[0].Kind() == reflect.String {
				return out[0].String()
			}
		}
	}
	panic("storage: 实体未实现 TableName()")
}

// normalize nil 指针 → nil（**DbTime nil 直接给 nil，避免 nil 指针调 Valuer panic）。
func normalize(v any) any {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Ptr && rv.IsNil() {
		return nil
	}
	return v
}

func joinQuoted(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = `"` + c + `"`
	}
	return strings.Join(q, ", ")
}

// scanInto 按列名映射扫描一行到结构体。
func scanInto(rows *sql.Rows, dest reflect.Value, m *typeMeta) error {
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	targets := make([]any, len(cols))
	for i, c := range cols {
		idx, ok := m.byCol[c]
		if !ok {
			var scratch any
			targets[i] = &scratch
			continue
		}
		targets[i] = dest.FieldByIndex(m.fields[idx].Index).Addr().Interface()
	}
	return rows.Scan(targets...)
}
