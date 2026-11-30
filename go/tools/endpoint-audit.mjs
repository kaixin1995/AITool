// 端点缺口审计门禁（G0.7）：.NET 控制器路由 × Go 已注册路由。
// 用法：node go/tools/endpoint-audit.mjs [--update-baseline]
// 产物：go/test/fixtures/dotnet-endpoints.json（基线）+ 控制台缺口报告。
// 规则：本分支 .NET 源码位于 _reference/dotnet/（gitignore，仅本地参考）；
//       Go 侧扫描 go/**/*.go 的 chi 路由注册与 MountAdmin/MountInbound 前缀。
// 纪律：端点存在 ≠ 行为对齐——本工具只锁「数量与路径缺口」这一层，行为对齐
//       仍须逐控制器对照 .NET 源码（见 docs/go-rewrite-plan.md G0.7）。
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const DOTNET_CTRL = path.join(ROOT, '_reference/dotnet/src/AITool.Web/Controllers');
const GO_DIR = path.join(ROOT, 'go');
const BASELINE = path.join(ROOT, 'go/test/fixtures/dotnet-endpoints.json');

const VERBS = ['get', 'post', 'put', 'delete', 'patch'];
const isWs = (c) => c === ' ' || c === '\t' || c === '\n' || c === '\r';

function walk(d, out = [], skip = new Set(['bin', 'obj', 'node_modules', 'wwwroot', 'target'])) {
  for (const e of fs.readdirSync(d, { withFileTypes: true })) {
    if (skip.has(e.name)) continue;
    const p = path.join(d, e.name);
    if (e.isDirectory()) walk(p, out, skip);
    else out.push(p);
  }
  return out;
}

// ---------- 1. .NET 控制器端点 ----------
function parseDotnet() {
  const out = [];
  for (const f of walk(DOTNET_CTRL).filter((x) => x.endsWith('.cs'))) {
    const src = fs.readFileSync(f, 'utf8');
    const baseAt = src.indexOf('[Route("');
    let base = '';
    if (baseAt >= 0) {
      const openQuote = baseAt + 7;
      const be = src.indexOf('"', openQuote + 1);
      if (be >= 0) base = src.slice(openQuote + 1, be);
    }
    let i = 0;
    for (;;) {
      const at = src.indexOf('[Http', i);
      if (at < 0) break;
      const paren = src.indexOf('(', at);
      const verb = src.slice(at + 5, paren).toUpperCase();
      if (!VERBS.includes(verb.toLowerCase())) { i = at + 5; continue; }
      const closeParen = src.indexOf(')', paren);
      let sub = '';
      const inner = src.slice(paren + 1, closeParen).trim();
      if (inner.length > 1 && inner.startsWith('"') && inner.endsWith('"')) sub = inner.slice(1, -1);
      i = closeParen + 1;
      sub = sub.replace(/\{(\w+):\w+\}/g, '{$1}');
      let full = sub.startsWith('/') ? sub : '/' + base + (sub ? '/' + sub : '');
      while (full.includes('//')) full = full.replace('//', '/');
      if (full.length > 1 && full.endsWith('/')) full = full.slice(0, -1);
      out.push({ verb, path: full, file: path.basename(f) });
    }
  }
  return out;
}

// ---------- 2. Go 已注册路由 ----------
// chi 侧路由来自三类位置：
//   a) web 根路由（internal/web/server.go：/health、/api/auth/status 等绝对路径）
//   b) kernel 控制面（internal/kernel：/api/admin/plugins/*）
//   c) 插件贡献的 MountAdmin/MountInbound 前缀 + 同文件内 r.Verb("sub") 注册
const KNOWN_PREFIXES = ['/api/admin/plugins'];

function parseGo() {
  const out = [];
  for (const f of walk(GO_DIR).filter((x) => x.endsWith('.go') && !x.endsWith('_test.go'))) {
    const rel = path.relative(GO_DIR, f).replaceAll('\\', '/');
    const src = fs.readFileSync(f, 'utf8');
    // 同文件内的挂载前缀（RouteMount{Pattern: "..."}）
    const prefixes = [...KNOWN_PREFIXES];
    let pi = 0;
    for (;;) {
      const at = src.indexOf('Pattern: "', pi);
      if (at < 0) break;
      const s = src.indexOf('"', at + 10);
      if (s < 0) break;
      prefixes.push(src.slice(at + 10, s));
      pi = s;
    }
    // 动词注册：r.Get("path"...)/root.Get(...)/.DELETE(...)
    const cap = (v) => v[0].toUpperCase() + v.slice(1);
    let i = 0;
    for (;;) {
      let hit = -1, verb = '';
      for (const v of VERBS) {
        for (const call of [`.${v}("`, `.${cap(v)}("`, `.${v.toUpperCase()}("`]) {
          const at = src.indexOf(call, i);
          if (at >= 0 && (hit === -1 || at < hit)) { hit = at; verb = v.toUpperCase(); }
        }
      }
      if (hit < 0) break;
      const qs = src.indexOf('"', hit);
      const qe = src.indexOf('"', qs + 1);
      if (qe < 0) { i = hit + 1; continue; }
      let p = src.slice(qs + 1, qe);
      i = qe + 1;
      if (p === '/') {
        // 挂载根：展开为各前缀根
        for (const pre of prefixes) out.push({ verb, path: pre, file: rel });
        continue;
      }
      if (p.startsWith('/')) {
        // 相对子路径 → 与同文件前缀组合（前缀含通配则同样组合）
        for (const pre of prefixes) {
          let full = pre + p;
          while (full.includes('//')) full = full.replace('//', '/');
          out.push({ verb, path: full, file: rel });
        }
      } else if (p.includes(':')) {
        continue; // chi URL 参数在非路径首位置的情况，跳过
      }
    }
  }
  // 去重
  const seen = new Set();
  return out.filter((e) => {
    const k = e.verb + ' ' + e.path;
    if (seen.has(k)) return false;
    seen.add(k);
    return true;
  });
}

// ---------- 3. 比对与报告 ----------
function pathMatches(dotnetPath, goPaths) {
  // 精确 / 模板参数归一（{id} 段互相匹配）
  const norm = (p) => p.replaceAll(/\{[^/}]+\}/g, '{}');
  const n = norm(dotnetPath);
  return goPaths.some((g) => norm(g) === n);
}

const dotnet = parseDotnet();
const update = process.argv.includes('--update-baseline');
if (update) {
  fs.mkdirSync(path.dirname(BASELINE), { recursive: true });
  fs.writeFileSync(BASELINE, JSON.stringify(dotnet, null, 2));
  console.log(`基线已更新：${dotnet.length} 个端点 → ${path.relative(ROOT, BASELINE)}`);
}
const baseline = update ? dotnet : JSON.parse(fs.readFileSync(BASELINE, 'utf8'));
const goRoutes = parseGo();
const goKeys = new Set(goRoutes.map((e) => e.verb + ' ' + e.path));

const missing = baseline.filter((e) => !pathMatches(e.path, goRoutes.filter((g) => g.verb === e.verb).map((g) => g.path)));
const coveredByFile = {};
for (const e of baseline) {
  const key = e.verb + ' ' + e.path;
  if (goKeys.has(key)) (coveredByFile[e.file] ||= []).push(key);
}

console.log('==== 端点审计 ====');
console.log(`.NET 基线端点：${baseline.length}`);
console.log(`Go 已注册路由：${goRoutes.length}`);
console.log(`已覆盖：${baseline.length - missing.length}　缺失：${missing.length}`);
if (missing.length) {
  const byFile = {};
  for (const m of missing) (byFile[m.file] ||= []).push(`${m.verb} ${m.path}`);
  for (const [f, list] of Object.entries(byFile)) {
    console.log(`\n[缺] ${f} (${list.length})`);
    for (const l of list) console.log('  ' + l);
  }
  process.exitCode = 1;
} else {
  console.log('✓ 无缺口');
}
