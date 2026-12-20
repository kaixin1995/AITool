// Package storage 轻量 db-tag 反射行映射（SqlSugar-lite）：
// 实体 `db:"ColumnName"` 标签 ↔ SQL 列；`dbpk:"1"` 标记主键列。
// 仅用于管理面/批量面查询写入；热路径高频 SQL 仍可手写（本包零强制）。
package storage

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
)

// TableNameer 实体表名接口。
type TableNameer interface{ TableName() string }

type typeMeta struct {
	cols   []string // 按字段顺序的列名
	pkCols []string // 主键列
	secret []bool   // dbsecret:"1" 敏感列标记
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
		m.secret = append(m.secret, f.Tag.Get("dbsecret") == "1")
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
		val := normalize(rv.Elem().FieldByIndex(f.Index).Interface())
		if m.secret[i] {
			val = SealArg(val)
		}
		args[i] = val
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
		val := normalize(reflect.ValueOf(entity).Elem().FieldByIndex(f.Index).Interface())
		if m.secret[i] {
			val = SealArg(val)
		}
		uargs = append(uargs, val)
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
// 对非指针标量/Scanner 字段自动启用 NULL 安全包装（对齐 .NET SqlSugar DBNull→default(T) 语义），
// 指针字段保持原生 nil 语义以维持 JSON null 契约。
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
		targets[i] = nullSafeTarget(dest.FieldByIndex(m.fields[idx].Index))
	}
	return rows.Scan(targets...)
}

func nullSafeTarget(fv reflect.Value) any {
	if fv.Kind() == reflect.Ptr {
		if fv.Type().Elem().Implements(scannerPtrElemType) || reflect.PointerTo(fv.Type().Elem()).Implements(scannerType) {
			return &nullSafePtrScanner{dst: fv}
		}
		return fv.Addr().Interface()
	}
	addr := fv.Addr().Interface()
	if sc, ok := addr.(sql.Scanner); ok {
		return &nullSafeScanner{inner: sc, dst: fv}
	}
	switch fv.Kind() {
	case reflect.Bool:
		return &nullSafeBool{dst: fv}
	case reflect.String:
		return &nullSafeString{dst: fv}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return &nullSafeInt{dst: fv}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return &nullSafeUint{dst: fv}
	case reflect.Float32, reflect.Float64:
		return &nullSafeFloat{dst: fv}
	default:
		return addr
	}
}

var (
	scannerType        = reflect.TypeOf((*sql.Scanner)(nil)).Elem()
	scannerPtrElemType = scannerType
)

// nullSafePtrScanner 兼容可空 Scanner 指针列（如 *domain.DbTime）：NULL 或空白字符串统一置 nil，
// 防止老库脏空串导致扫描整表失败。
type nullSafePtrScanner struct {
	dst reflect.Value
}

func (n *nullSafePtrScanner) Scan(src any) error {
	if src == nil {
		n.dst.SetZero()
		return nil
	}
	switch v := src.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			n.dst.SetZero()
			return nil
		}
	case []byte:
		if strings.TrimSpace(string(v)) == "" {
			n.dst.SetZero()
			return nil
		}
	}
	elem := reflect.New(n.dst.Type().Elem())
	sc, ok := elem.Interface().(sql.Scanner)
	if !ok {
		return fmt.Errorf("storage: %s 未实现 sql.Scanner", n.dst.Type())
	}
	if err := sc.Scan(src); err != nil {
		return err
	}
	n.dst.Set(elem)
	return nil
}

type nullSafeScanner struct {
	inner sql.Scanner
	dst   reflect.Value
}

func (n *nullSafeScanner) Scan(src any) error {
	if src == nil {
		n.dst.SetZero()
		return nil
	}
	switch v := src.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			n.dst.SetZero()
			return nil
		}
	case []byte:
		if strings.TrimSpace(string(v)) == "" {
			n.dst.SetZero()
			return nil
		}
	}
	return n.inner.Scan(src)
}

type nullSafeBool struct{ dst reflect.Value }

func (n *nullSafeBool) Scan(src any) error {
	if src == nil {
		n.dst.SetBool(false)
		return nil
	}
	switch v := src.(type) {
	case bool:
		n.dst.SetBool(v)
		return nil
	case int64:
		n.dst.SetBool(v != 0)
		return nil
	case float64:
		n.dst.SetBool(v != 0)
		return nil
	case []byte:
		return n.parseString(string(v))
	case string:
		return n.parseString(v)
	default:
		return fmt.Errorf("storage: cannot convert %T to bool", src)
	}
}

func (n *nullSafeBool) parseString(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		n.dst.SetBool(false)
		return nil
	}
	if b, err := strconv.ParseBool(s); err == nil {
		n.dst.SetBool(b)
		return nil
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		n.dst.SetBool(i != 0)
		return nil
	}
	return fmt.Errorf("storage: cannot convert %q to bool", s)
}

type nullSafeString struct{ dst reflect.Value }

func (n *nullSafeString) Scan(src any) error {
	if src == nil {
		n.dst.SetString("")
		return nil
	}
	switch v := src.(type) {
	case string:
		n.dst.SetString(v)
	case []byte:
		n.dst.SetString(string(v))
	default:
		n.dst.SetString(fmt.Sprint(v))
	}
	return nil
}

type nullSafeInt struct{ dst reflect.Value }

func (n *nullSafeInt) Scan(src any) error {
	if src == nil {
		n.dst.SetInt(0)
		return nil
	}
	switch v := src.(type) {
	case int64:
		n.dst.SetInt(v)
		return nil
	case float64:
		n.dst.SetInt(int64(v))
		return nil
	case bool:
		if v {
			n.dst.SetInt(1)
		} else {
			n.dst.SetInt(0)
		}
		return nil
	case []byte:
		s := strings.TrimSpace(string(v))
		if s == "" {
			n.dst.SetInt(0)
			return nil
		}
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		n.dst.SetInt(i)
		return nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			n.dst.SetInt(0)
			return nil
		}
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return err
		}
		n.dst.SetInt(i)
		return nil
	default:
		return fmt.Errorf("storage: cannot convert %T to int", src)
	}
}

type nullSafeUint struct{ dst reflect.Value }

func (n *nullSafeUint) Scan(src any) error {
	if src == nil {
		n.dst.SetUint(0)
		return nil
	}
	switch v := src.(type) {
	case int64:
		if v < 0 {
			return fmt.Errorf("storage: cannot convert negative %d to uint", v)
		}
		n.dst.SetUint(uint64(v))
		return nil
	case float64:
		if v < 0 {
			return fmt.Errorf("storage: cannot convert negative %f to uint", v)
		}
		n.dst.SetUint(uint64(v))
		return nil
	case []byte:
		s := strings.TrimSpace(string(v))
		if s == "" {
			n.dst.SetUint(0)
			return nil
		}
		u, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return err
		}
		n.dst.SetUint(u)
		return nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			n.dst.SetUint(0)
			return nil
		}
		u, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return err
		}
		n.dst.SetUint(u)
		return nil
	default:
		return fmt.Errorf("storage: cannot convert %T to uint", src)
	}
}

type nullSafeFloat struct{ dst reflect.Value }

func (n *nullSafeFloat) Scan(src any) error {
	if src == nil {
		n.dst.SetFloat(0)
		return nil
	}
	switch v := src.(type) {
	case float64:
		n.dst.SetFloat(v)
		return nil
	case int64:
		n.dst.SetFloat(float64(v))
		return nil
	case []byte:
		s := strings.TrimSpace(string(v))
		if s == "" {
			n.dst.SetFloat(0)
			return nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return err
		}
		n.dst.SetFloat(f)
		return nil
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			n.dst.SetFloat(0)
			return nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return err
		}
		n.dst.SetFloat(f)
		return nil
	default:
		return fmt.Errorf("storage: cannot convert %T to float", src)
	}
}
