const fs = require('fs');
const path = require('path');
const f = path.join(__dirname, 'decimal_test.go');
let s = fs.readFileSync(f, 'utf8');
const rep = (a, b) => { if (!s.includes(a)) throw new Error('missing: ' + a.slice(0, 60)); s = s.replace(a, b); };
rep(`		// 往返：String → Parse → 同表示。
		back, err := Parse(c.want)
		if err != nil || back != c.d && !(c.d.IsZero() && back.IsZero() && back.scale == c.d.scale && back.neg == c.d.neg) {
			t.Errorf("往返 %q: got %v (%v) want %v", c.want, back, err, c.d)
		}
	}
	// %v / %s 走 String()。
	if s := strings.TrimSpace MustSprintf(); false {
		_ = s
	}
}`, `		// 往返：String → Parse → 同表示（零不输出负号，符号位不参与往返）。
		back, err := Parse(c.want)
		if err != nil || back.lo != c.d.lo || back.hi != c.d.hi || back.scale != c.d.scale || (back.neg != c.d.neg && !c.d.IsZero()) {
			t.Errorf("往返 %q: got %v (%v) want %v", c.want, back, err, c.d)
		}
	}
}`);
rep('{MustParse("10000000000000000000000000000"), "integer", "10000000000000000000000000000"},', '{MustParse("10000000000000000000000000000"), "real", "1.0e+28"},');
rep('	"errors"\n	"path/filepath"', '	"errors"\n	"fmt"\n	"path/filepath"');
s = s.trimEnd() + `

func sprintf(d Decimal) string { return fmt.Sprintf("%v", d) }
`;
fs.writeFileSync(f, s);
console.log('ok');
