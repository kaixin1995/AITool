package sqlite

import (
	"strings"
	"sync"
)

// columnSpec 描述 DDL 中单列的元信息（来源唯一：schemaDDL）。
type columnSpec struct {
	Name       string
	Type       string
	NotNull    bool
	PrimaryKey bool
}

// tableSpec 描述单表的列定义（保持 DDL 声明顺序）。
type tableSpec struct {
	Table   string
	Columns []columnSpec
	ByName  map[string]columnSpec
}

// tableColumnSpecs 从 schemaDDL 解析出 {表: {列: 类型}}（单一来源，避免双份维护）。
// 用于老库 pragma_table_info 差集补列。
func tableColumnSpecs() map[string]map[string]string {
	initParsedSchema()
	return specs
}

// tableSchemaSpecs 返回带完整可空性与主键信息的表结构列表。
func tableSchemaSpecs() []tableSpec {
	initParsedSchema()
	return fullSpecs
}

var (
	once      sync.Once
	specs     map[string]map[string]string
	fullSpecs []tableSpec
)

func initParsedSchema() {
	once.Do(func() {
		specs = make(map[string]map[string]string, len(schemaDDL))
		fullSpecs = make([]tableSpec, 0, len(schemaDDL))
		for _, ddl := range schemaDDL {
			ts, ok := parseDDLFull(ddl)
			if !ok {
				continue
			}
			m := make(map[string]string, len(ts.Columns))
			for _, c := range ts.Columns {
				m[c.Name] = c.Type
			}
			specs[ts.Table] = m
			fullSpecs = append(fullSpecs, ts)
		}
	})
}

// parseDDL 解析一条 CREATE TABLE：提取表名与 {列名: 类型}。
func parseDDL(ddl string) (string, map[string]string, bool) {
	ts, ok := parseDDLFull(ddl)
	if !ok {
		return "", nil, false
	}
	cols := make(map[string]string, len(ts.Columns))
	for _, c := range ts.Columns {
		cols[c.Name] = c.Type
	}
	return ts.Table, cols, true
}

// parseDDLFull 解析一条 CREATE TABLE，提取表名、列类型、NOT NULL 与 PRIMARY KEY 标记。
func parseDDLFull(ddl string) (tableSpec, bool) {
	const marker = `EXISTS "`
	at := strings.Index(ddl, marker)
	if at < 0 {
		return tableSpec{}, false
	}
	nameStart := at + len(marker)
	nameEnd := strings.Index(ddl[nameStart:], `"`)
	if nameEnd < 0 {
		return tableSpec{}, false
	}
	table := ddl[nameStart : nameStart+nameEnd]

	open := strings.IndexByte(ddl, '(')
	closeIdx := strings.LastIndexByte(ddl, ')')
	if open < 0 || closeIdx <= open {
		return tableSpec{}, false
	}
	body := ddl[open+1 : closeIdx]

	ts := tableSpec{
		Table:  table,
		ByName: map[string]columnSpec{},
	}
	pkSet := map[string]bool{}
	for _, part := range splitTopLevel(body) {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.HasPrefix(part, `"`) {
			// 复合主键约束行：Primary key("Col1","Col2")
			upper := strings.ToUpper(part)
			if strings.HasPrefix(upper, "PRIMARY KEY") {
				if l := strings.IndexByte(part, '('); l >= 0 {
					if r := strings.LastIndexByte(part, ')'); r > l {
						for _, pkCol := range strings.Split(part[l+1:r], ",") {
							pkCol = strings.Trim(strings.TrimSpace(pkCol), `"`)
							if pkCol != "" {
								pkSet[pkCol] = true
							}
						}
					}
				}
			}
			continue
		}
		qe := strings.IndexByte(part[1:], '"')
		if qe < 0 {
			continue
		}
		col := part[1 : 1+qe]
		rest := strings.TrimSpace(part[2+qe:])
		upperRest := strings.ToUpper(rest)
		notNull := strings.Contains(upperRest, "NOT NULL") || strings.Contains(upperRest, "NOT  NULL")
		isPK := strings.Contains(upperRest, "PRIMARY KEY")
		colType := cutAt(rest, " NOT NULL", " NULL", " PRIMARY", " NOT  NULL", " DEFAULT")
		cs := columnSpec{
			Name:       col,
			Type:       colType,
			NotNull:    notNull,
			PrimaryKey: isPK,
		}
		ts.Columns = append(ts.Columns, cs)
		ts.ByName[col] = cs
	}
	if len(pkSet) > 0 {
		for i := range ts.Columns {
			if pkSet[ts.Columns[i].Name] {
				ts.Columns[i].PrimaryKey = true
				ts.ByName[ts.Columns[i].Name] = ts.Columns[i]
			}
		}
	}
	return ts, true
}

// columnDefaultLiteralAndValue 返回老库 NOT NULL 列缺失/为 NULL 时的安全默认值
// （严格对齐 .NET Domain 实体属性初始值，确保无损迁移不丢失任何非空字段）。
func columnDefaultLiteralAndValue(table, col, colType string) (sqlLiteral string, value any) {
	switch table {
	case "Sites":
		switch col {
		case "EndpointPathMode":
			return "'standard-root'", "standard-root"
		case "ProtocolType":
			return "'OpenAI'", "OpenAI"
		case "SupportsOpenAi", "IsEnabled":
			return "1", 1
		case "ClientEmulation":
			return "'None'", "None"
		}
	case "SiteKeys", "CodexAccounts", "KimiAccounts", "XaiAccounts", "DeviceOAuthAccounts",
		"ProxyAccessKeys", "CompatibilityProfiles":
		if col == "IsEnabled" {
			return "1", 1
		}
	case "GoogleAccounts":
		switch col {
		case "AccountKind":
			return "'Antigravity'", "Antigravity"
		case "IsEnabled":
			return "1", 1
		}
	case "ModelLibraryItems":
		switch col {
		case "ModelType":
			return "'chat'", "chat"
		case "ClientEmulation":
			return "'None'", "None"
		case "IsEnabled":
			return "1", 1
		}
	case "SiteModelMappings":
		switch col {
		case "ClientEmulation":
			return "'None'", "None"
		case "IsEnabled":
			return "1", 1
		}
	case "DetectionTasks":
		switch col {
		case "IntervalSeconds":
			return "60", 60
		case "IsEnabled":
			return "1", 1
		}
	case "ProxyRouteRules":
		switch col {
		case "TargetKind":
			return "'Site'", "Site"
		case "AvailabilityMode":
			return "'AllDay'", "AllDay"
		case "IsEnabled":
			return "1", 1
		}
	case "ProxyProfiles":
		switch col {
		case "Revision", "IsEnabled":
			return "1", 1
		}
	case "SystemRuntimeSettings":
		switch col {
		case "ProxyRequestTimeoutSeconds", "DetectionRequestTimeoutSeconds":
			return "60", 60
		case "ProxyRetryCount", "DetectionConcurrency":
			return "1", 1
		case "CircuitBreakerFailureThreshold":
			return "5", 5
		case "CircuitBreakerRecoveryMinutes":
			return "2", 2
		case "UsageLogRetentionDays":
			return "7", 7
		case "UsageLogAutoCleanupEnabled", "DeveloperTraceEnabled", "DeveloperFailureDumpEnabled",
			"DeveloperSimulatorEnabled", "DeveloperProtocolDiagnosticsEnabled", "DeveloperSqlMigrationsEnabled":
			return "1", 1
		case "ConcurrencyQueueTimeoutSeconds":
			return "120", 120
		case "CodexInspectionIntervalSeconds":
			return "1800", 1800
		case "CodexQuotaMaxCacheHours":
			return "6", 6
		case "CodexAutoDisableThresholdPercent":
			return "95", 95
		}
	}

	// 按列类型兜底默认值（与 C# / SqlSugar DBNull→default(T) 语义一致）
	lower := strings.ToLower(strings.TrimSpace(colType))
	switch {
	case strings.HasPrefix(lower, "bit"),
		strings.HasPrefix(lower, "int"),
		strings.HasPrefix(lower, "bigint"),
		strings.HasPrefix(lower, "real"),
		strings.HasPrefix(lower, "decimal"),
		strings.HasPrefix(lower, "numeric"):
		return "0", 0
	case strings.HasPrefix(lower, "datetime"):
		return "'1970-01-01 00:00:00'", "1970-01-01 00:00:00"
	case strings.HasPrefix(lower, "uniqueidentifier"):
		return "'00000000-0000-0000-0000-000000000000'", "00000000-0000-0000-0000-000000000000"
	default:
		return "''", ""
	}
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
