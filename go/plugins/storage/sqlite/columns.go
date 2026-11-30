package sqlite

import (
	"strings"
	"sync"
)

// tableColumnSpecs 从 schemaDDL 解析出 {表: {列: 类型}}（单一来源，避免双份维护）。
// 用于老库 pragma_table_info 差集补列。
func tableColumnSpecs() map[string]map[string]string {
	once.Do(func() {
		specs = make(map[string]map[string]string, len(schemaDDL))
		for _, ddl := range schemaDDL {
			table, cols, ok := parseDDL(ddl)
			if !ok {
				continue
			}
			specs[table] = cols
		}
	})
	return specs
}

var (
	once  sync.Once
	specs map[string]map[string]string
)

// parseDDL 解析一条 CREATE TABLE：
// 提取表名与每个顶层逗号分段的「"列名" 类型 可空性」。
func parseDDL(ddl string) (string, map[string]string, bool) {
	const marker = `EXISTS "`
	at := strings.Index(ddl, marker)
	if at < 0 {
		return "", nil, false
	}
	nameStart := at + len(marker)
	nameEnd := strings.Index(ddl[nameStart:], `"`)
	if nameEnd < 0 {
		return "", nil, false
	}
	table := ddl[nameStart : nameStart+nameEnd]

	open := strings.IndexByte(ddl, '(')
	closeIdx := strings.LastIndexByte(ddl, ')')
	if open < 0 || closeIdx <= open {
		return "", nil, false
	}
	body := ddl[open+1 : closeIdx]

	cols := map[string]string{}
	for _, part := range splitTopLevel(body) {
		part = strings.TrimSpace(part)
		if part == "" || !strings.HasPrefix(part, `"`) {
			continue // 约束行（Primary key 等）
		}
		qe := strings.IndexByte(part[1:], '"')
		if qe < 0 {
			continue
		}
		col := part[1 : 1+qe]
		rest := strings.TrimSpace(part[2+qe:])
		// 类型段：截到 NOT NULL / NULL / PRIMARY 之前
		rest = cutAt(rest, " NOT NULL", " NULL", " PRIMARY", " NOT  NULL")
		cols[col] = rest
	}
	return table, cols, true
}

// splitTopLevel 顶层逗号分段（括号感知）。
func splitTopLevel(s string) []string {
	var parts []string
	depth := 0
	last := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, s[last:i])
				last = i + 1
			}
		}
	}
	parts = append(parts, s[last:])
	return parts
}

// cutAt 在任一标记首次出现处截断。
func cutAt(s string, marks ...string) string {
	best := len(s)
	for _, m := range marks {
		if i := strings.Index(s, m); i >= 0 && i < best {
			best = i
		}
	}
	return strings.TrimSpace(s[:best])
}
