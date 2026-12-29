const fs = require('fs');
const path = require('path');
const f = path.join(__dirname, 'golden_test.go');
let s = fs.readFileSync(f, 'utf8');
const rep = (a, b) => { if (!s.includes(a)) throw new Error('missing: ' + a.slice(0, 60)); s = s.replace(a, b); };
rep(`	case "dec_binop":
		x, y := MustParse(s.A), MustParse(s.B)
		var d Decimal`, `	case "dec_binop":
		// 操作数本身可能超出 decimal 范围（.NET 侧在 try 内解析失败，同样记为异常结果）。
		x, xerr := Parse(s.A)
		y, yerr := Parse(s.B)
		if xerr != nil || yerr != nil {
			if xerr == nil {
				xerr = yerr
			}
			expectErrorKind(t, ctx, s.Result, xerr)
			return
		}
		var d Decimal`);
fs.writeFileSync(f, s);
console.log('ok');
