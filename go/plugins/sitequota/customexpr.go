package sitequota

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"unicode"
)

const customLevelLabel = "自定义余额"

// CustomBalanceProvider 自定义表达式余额查询供应商（new-api/one-api 等通用中转站）。
type CustomBalanceProvider struct{}

func (p *CustomBalanceProvider) ProviderKey() string   { return "custom-balance" }
func (p *CustomBalanceProvider) ProviderLabel() string { return customLevelLabel }

func (p *CustomBalanceProvider) MatchesSite(sc SiteContext) bool {
	return sc.Balance != nil
}

func (p *CustomBalanceProvider) Query(ctx context.Context, sc SiteContext, apiKey string) QueryResult {
	cfg := sc.Balance
	if cfg == nil {
		return QueryResult{Error: strPtr("未配置自定义余额查询规则")}
	}
	client, release, err := acquireHTTPClient(ctx, sc)
	if err != nil {
		return QueryResult{Error: strPtr("网络策略解析失败：" + err.Error())}
	}
	if release != nil {
		defer release()
	}
	method := http.MethodGet
	var bodyReader io.Reader
	if strings.EqualFold(cfg.Method, "POST") {
		method = http.MethodPost
		bodyReader = bytes.NewBufferString("{}")
	}
	req, err := http.NewRequestWithContext(ctx, method, cfg.URL, bodyReader)
	if err != nil {
		return QueryResult{Error: strPtr("网络错误：" + err.Error())}
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		return QueryResult{Error: strPtr("网络错误：" + err.Error())}
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return QueryResult{Error: strPtr("网络错误：" + err.Error())}
	}
	respBody := string(respBytes)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return QueryResult{
			CredentialInvalid: true,
			Error:             strPtr(fmt.Sprintf("认证失败（HTTP %d），请检查密钥", resp.StatusCode)),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return QueryResult{Error: strPtr(fmt.Sprintf("上游返回 %d：%s", resp.StatusCode, truncateText(respBody, 200)))}
	}

	val, evalErr := EvaluateBalanceExpression(cfg.Expression, respBody)
	if evalErr != nil {
		msg := evalErr.Error()
		return QueryResult{Error: &msg}
	}

	rounded := math.Round(val*10000) / 10000
	snapBytes, _ := json.Marshal(struct {
		Balance  float64 `json:"balance"`
		Currency string  `json:"currency"`
	}{Balance: rounded, Currency: cfg.Currency})

	lvl := customLevelLabel
	return QueryResult{
		Success:  true,
		Level:    &lvl,
		RawJSON:  string(snapBytes),
		Balances: []BalanceInfo{{Currency: cfg.Currency, TotalBalance: rounded}},
	}
}

func (p *CustomBalanceProvider) ParseCached(rawJSON string) *QueryResult {
	var snap struct {
		Balance  *float64 `json:"balance"`
		Currency string   `json:"currency"`
	}
	if json.Unmarshal([]byte(rawJSON), &snap) != nil || snap.Balance == nil {
		return nil
	}
	curr := strings.TrimSpace(snap.Currency)
	if curr == "" {
		curr = "USD"
	}
	val := math.Round(*snap.Balance*10000) / 10000
	lvl := customLevelLabel
	return &QueryResult{
		Success:  true,
		Level:    &lvl,
		RawJSON:  rawJSON,
		Balances: []BalanceInfo{{Currency: curr, TotalBalance: val}},
	}
}

// EvaluateBalanceExpression 在 JSON 响应体上求值 magpie 风格余额表达式：
// 支持 $.a.b[0].c / $data.a.b、数值、+ - * /、括号与一元负号。
func EvaluateBalanceExpression(expression, jsonBody string) (float64, error) {
	var root any
	dec := json.NewDecoder(strings.NewReader(jsonBody))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		return 0, errors.New("余额接口响应不是有效 JSON")
	}
	if strings.TrimSpace(expression) == "" {
		v, ok := readAnyFloat(root)
		if !ok {
			return 0, errors.New("未配置提取表达式，且响应根不是数值")
		}
		return v, nil
	}
	p := exprParser{text: expression, root: root}
	res, err := p.parseExpr()
	if err != nil {
		return 0, err
	}
	p.skipWS()
	if p.pos < len(p.text) {
		return 0, fmt.Errorf("表达式在位置 %d 之后还有未识别内容", p.pos)
	}
	if math.IsNaN(res) || math.IsInf(res, 0) {
		return 0, errors.New("表达式计算结果不是有效数值")
	}
	return res, nil
}

type exprParser struct {
	text string
	pos  int
	root any
}

func (p *exprParser) peek() byte {
	if p.pos >= len(p.text) {
		return 0
	}
	return p.text[p.pos]
}

func (p *exprParser) skipWS() {
	for p.pos < len(p.text) && unicode.IsSpace(rune(p.text[p.pos])) {
		p.pos++
	}
}

func (p *exprParser) parseExpr() (float64, error) {
	left, err := p.parseTerm()
	if err != nil {
		return 0, err
	}
	for {
		p.skipWS()
		switch p.peek() {
		case '+':
			p.pos++
			r, err := p.parseTerm()
			if err != nil {
				return 0, err
			}
			left += r
		case '-':
			p.pos++
			r, err := p.parseTerm()
			if err != nil {
				return 0, err
			}
			left -= r
		default:
			return left, nil
		}
	}
}

func (p *exprParser) parseTerm() (float64, error) {
	left, err := p.parseFactor()
	if err != nil {
		return 0, err
	}
	for {
		p.skipWS()
		switch p.peek() {
		case '*':
			p.pos++
			r, err := p.parseFactor()
			if err != nil {
				return 0, err
			}
			left *= r
		case '/':
			p.pos++
			r, err := p.parseFactor()
			if err != nil {
				return 0, err
			}
			if math.Abs(r) < 1e-18 {
				return 0, errors.New("表达式除以 0")
			}
			left /= r
		default:
			return left, nil
		}
	}
}

func (p *exprParser) parseFactor() (float64, error) {
	p.skipWS()
	ch := p.peek()
	if ch == '-' {
		p.pos++
		v, err := p.parseFactor()
		return -v, err
	}
	if ch == '(' {
		p.pos++
		v, err := p.parseExpr()
		if err != nil {
			return 0, err
		}
		p.skipWS()
		if p.peek() != ')' {
			return 0, errors.New("表达式缺少右括号")
		}
		p.pos++
		return v, nil
	}
	if ch == '$' {
		return p.readPathValue()
	}
	if ch >= '0' && ch <= '9' {
		return p.readNumber()
	}
	return 0, fmt.Errorf("表达式在位置 %d 出现无法识别的字符「%c」", p.pos, ch)
}

func (p *exprParser) readPathValue() (float64, error) {
	p.pos++ // skip $
	if p.pos+4 <= len(p.text) && p.text[p.pos:p.pos+4] == "data" &&
		(p.pos+4 == len(p.text) || p.text[p.pos+4] == '.' || p.text[p.pos+4] == '[' || unicode.IsSpace(rune(p.text[p.pos+4]))) {
		p.pos += 4
	}
	cur := p.root
	consumed := false
	for p.pos < len(p.text) {
		switch p.text[p.pos] {
		case '.':
			p.pos++
			start := p.pos
			for p.pos < len(p.text) {
				c := p.text[p.pos]
				if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' {
					p.pos++
					continue
				}
				break
			}
			name := p.text[start:p.pos]
			if name == "" {
				return 0, errors.New("路径中「.」后缺少字段名")
			}
			obj, ok := cur.(map[string]any)
			if !ok {
				return 0, fmt.Errorf("路径 $.%s 在响应中不存在或不是对象", name)
			}
			next, exists := obj[name]
			if !exists {
				return 0, fmt.Errorf("路径 $.%s 在响应中不存在或不是对象", name)
			}
			cur = next
			consumed = true
		case '[':
			p.pos++
			start := p.pos
			for p.pos < len(p.text) && p.text[p.pos] != ']' {
				p.pos++
			}
			if p.pos >= len(p.text) {
				return 0, errors.New("路径中的数组下标无效")
			}
			idxStr := p.text[start:p.pos]
			p.pos++ // skip ]
			idx, err := strconv.Atoi(idxStr)
			if err != nil || idx < 0 {
				return 0, errors.New("路径中的数组下标无效")
			}
			arr, ok := cur.([]any)
			if !ok || idx >= len(arr) {
				return 0, fmt.Errorf("路径下标 [%d] 超出数组范围或目标不是数组", idx)
			}
			cur = arr[idx]
			consumed = true
		default:
			goto done
		}
	}
done:
	if !consumed {
		if v, ok := readAnyFloat(cur); ok {
			return v, nil
		}
	}
	v, ok := readAnyFloat(cur)
	if !ok {
		return 0, errors.New("路径取到的值不是数值（也非数字字符串）")
	}
	return v, nil
}

func (p *exprParser) readNumber() (float64, error) {
	start := p.pos
	for p.pos < len(p.text) {
		c := p.text[p.pos]
		if (c >= '0' && c <= '9') || c == '.' || c == 'e' || c == 'E' ||
			((c == '+' || c == '-') && p.pos > start && (p.text[p.pos-1] == 'e' || p.text[p.pos-1] == 'E')) {
			p.pos++
			continue
		}
		break
	}
	v, err := strconv.ParseFloat(p.text[start:p.pos], 64)
	if err != nil {
		return 0, fmt.Errorf("位置 %d 起的数字无效", start)
	}
	return v, nil
}
