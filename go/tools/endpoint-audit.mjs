// 端点缺口审计门禁（G0.7）：.NET 控制器路由 × Go 已注册路由。
// 用法：node go/tools/endpoint-audit.mjs [--update-baseline] [--verbose]
// 产物：go/test/fixtures/dotnet-endpoints.json（基线）+ 控制台缺口报告。
// 规则：本分支 .NET 源码位于 _reference/dotnet/（gitignore，仅本地参考）；
//       Go 侧按包解析 RouteMount / MountAdmin / MountInbound / r.Route / 包内常量拼接（跨文件解析）。
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const DOTNET_CTRL = path.join(ROOT, '_reference/dotnet/src/AITool.Web/Controllers');
const GO_DIR = path.join(ROOT, 'go');
const BASELINE = path.join(ROOT, 'go/test/fixtures/dotnet-endpoints.json');

const VERBS = ['get', 'post', 'put', 'delete', 'patch'];

function walk(d, out = [], skip = new Set(['bin', 'obj', 'node_modules', 'wwwroot', 'target', '_reference'])) {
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

// ---------- 2. Go AST 轻量扫描器（跨文件 + 常量表达式 + r.Route 嵌套） ----------
function stripCommentsAndNormalizeRaw(src) {
  let out = '';
  let i = 0;
  while (i < src.length) {
    const c = src[i];
    if (c === '/' && src[i + 1] === '/') {
      while (i < src.length && src[i] !== '\n') i++;
      continue;
    }
    if (c === '/' && src[i + 1] === '*') {
      i += 2;
      while (i < src.length && !(src[i] === '*' && src[i + 1] === '/')) i++;
      i += 2;
      continue;
    }
    if (c === '"' || c === '`') {
      const q = c;
      out += c;
      i++;
      while (i < src.length) {
        if (q === '"' && src[i] === '\\' && i + 1 < src.length) {
          out += src[i] + src[i + 1];
          i += 2;
          continue;
        }
        out += src[i];
        if (src[i] === q) { i++; break; }
        i++;
      }
      continue;
    }
    out += c;
    i++;
  }
  return out;
}

function unquoteLit(tok) {
  if (tok.startsWith('`') && tok.endsWith('`')) return tok.slice(1, -1);
  if (tok.startsWith('"') && tok.endsWith('"')) {
    try { return JSON.parse(tok); } catch { return tok.slice(1, -1); }
  }
  return tok;
}

// 计算 `"a" + ident + "b"` 字符串表达式
function evalStrExpr(expr, consts) {
  const parts = [];
  let i = 0;
  let ok = false;
  while (i < expr.length) {
    while (i < expr.length && /\s|\+/.test(expr[i])) i++;
    if (i >= expr.length) break;
    const c = expr[i];
    if (c === '"' || c === '`') {
      let j = i + 1;
      while (j < expr.length) {
        if (c === '"' && expr[j] === '\\') { j += 2; continue; }
        if (expr[j] === c) { j++; break; }
        j++;
      }
      parts.push(unquoteLit(expr.slice(i, j)));
      ok = true;
      i = j;
    } else if (/[A-Za-z_]/.test(c)) {
      let j = i + 1;
      while (j < expr.length && /[A-Za-z0-9_.]/.test(expr[j])) j++;
      const ident = expr.slice(i, j);
      if (consts.has(ident)) {
        parts.push(consts.get(ident));
        ok = true;
      } else {
        return null;
      }
      i = j;
    } else {
      return null;
    }
  }
  return ok ? parts.join('') : null;
}

function normalizeChiPath(p) {
  // 把 {id:[0-9a-fA-F]{8}-...}（含嵌套 {n} 量词）平衡匹配后统一为 {id}
  let out = '';
  for (let i = 0; i < p.length; i++) {
    if (p[i] !== '{') { out += p[i]; continue; }
    const end = findMatchingDelim(p, i, '{', '}');
    if (end < 0) { out += p[i]; continue; }
    const inner = p.slice(i + 1, end);
    const colon = inner.indexOf(':');
    const name = colon >= 0 ? inner.slice(0, colon) : inner;
    out += `{${name}}`;
    i = end;
  }
  return out;
}

function joinUrl(prefix, sub) {
  if (!sub || sub === '/') return prefix || '/';
  let joined = (prefix || '') + (sub.startsWith('/') ? sub : '/' + sub);
  while (joined.includes('//')) joined = joined.replace('//', '/');
  if (joined.length > 1 && joined.endsWith('/')) joined = joined.slice(0, -1);
  return joined;
}

function findMatchingDelim(src, openIdx, openCh, closeCh) {
  let depth = 0;
  let i = openIdx;
  while (i < src.length) {
    const c = src[i];
    if (c === '"' || c === '`' || c === "'") {
      const q = c;
      i++;
      while (i < src.length) {
        if (q !== '`' && src[i] === '\\') { i += 2; continue; }
        if (src[i] === q) { i++; break; }
        i++;
      }
      continue;
    }
    if (c === openCh) depth++;
    else if (c === closeCh) {
      depth--;
      if (depth === 0) return i;
    }
    i++;
  }
  return -1;
}

function extractPkgConsts(cleanFiles) {
  const consts = new Map();
  // 多轮展开以支持引用同包已定义常量
  for (let pass = 0; pass < 3; pass++) {
    for (const { clean } of cleanFiles) {
      const re = /\b([A-Za-z_][A-Za-z0-9_]*)\s*=\s*([^\n;)]+)/g;
      let m;
      while ((m = re.exec(clean)) !== null) {
        const val = evalStrExpr(m[2].trim(), consts);
        if (val !== null) consts.set(m[1], val);
      }
    }
  }
  return consts;
}

// 解析每个含 Pattern:/Mount: 的结构体元素（兼容 RouteMount{...} 与 []RouteMount{{...}, {...}}）
function collectMountBindings(cleanFiles, consts) {
  const funcPrefixes = new Map();
  const addPrefix = (fnName, pre) => {
    if (!fnName) return;
    if (!funcPrefixes.has(fnName)) funcPrefixes.set(fnName, new Set());
    funcPrefixes.get(fnName).add(pre);
  };

  for (const { clean } of cleanFiles) {
    const patRe = /\{\s*Pattern\s*:/g;
    let m;
    while ((m = patRe.exec(clean)) !== null) {
      const openBrace = m.index;
      const closeBrace = findMatchingDelim(clean, openBrace, '{', '}');
      if (closeBrace < 0) continue;
      const inner = clean.slice(openBrace + 1, closeBrace);
      const patMatch = inner.match(/^\s*Pattern\s*:\s*([^,\n}]+)/);
      if (!patMatch) continue;
      const pre = evalStrExpr(patMatch[1].trim(), consts);
      if (!pre) continue;
      const mountKey = /\bMount\s*:\s*/.exec(inner);
      if (!mountKey) continue;
      const afterMount = inner.slice(mountKey.index + mountKey[0].length);
      const inlineFn = /^func\s*\([^)]*\)\s*\{/.exec(afterMount);
      if (inlineFn) {
        const subOpen = inlineFn[0].length - 1;
        const subClose = findMatchingDelim(afterMount, subOpen, '{', '}');
        if (subClose > subOpen) {
          const fnBody = afterMount.slice(subOpen + 1, subClose);
          const callRe = /\b([A-Za-z_][A-Za-z0-9_]*)\s*\(\s*[A-Za-z_][A-Za-z0-9_]*\s*\)/g;
          let cm;
          while ((cm = callRe.exec(fnBody)) !== null) {
            addPrefix(cm[1], pre);
          }
        }
      } else {
        const rhs = afterMount.split(/[,\n}]/)[0].trim();
        const tail = rhs.match(/([A-Za-z_][A-Za-z0-9_]*)$/);
        if (tail) addPrefix(tail[1], pre);
      }
    }
  }
  return funcPrefixes;
}

function splitTopLevelFuncs(clean) {
  const funcs = [];
  const fnRe = /\bfunc\s+(?:\([^)]*\)\s*)?([A-Za-z_][A-Za-z0-9_]*)\s*\([^)]*\)/g;
  let m;
  while ((m = fnRe.exec(clean)) !== null) {
    // 跳过无函数体或类型定义之后才出现 '{' 的接口签名
    let k = m.index + m[0].length;
    while (k < clean.length && clean[k] !== '{' && clean[k] !== '\n') k++;
    if (clean[k] !== '{') {
      // 可能跨换行有返回值类型再 '{'
      const look = clean.slice(m.index + m[0].length, m.index + m[0].length + 120);
      const braceOffset = look.indexOf('{');
      const nlAfterSig = look.indexOf('\n');
      if (braceOffset < 0 || (nlAfterSig >= 0 && nlAfterSig < braceOffset)) continue;
      k = m.index + m[0].length + braceOffset;
    }
    const end = findMatchingDelim(clean, k, '{', '}');
    if (end < 0) continue;
    funcs.push({ name: m[1], body: clean.slice(k + 1, end) });
    fnRe.lastIndex = end + 1;
  }
  return funcs;
}

function scanBlockRoutes(body, prefixes, consts, out, rel) {
  // 扫描当前块中顶层 RouteMount inline func、r.Route(...)、以及 .Verb(path, ...)
  // 为了支持嵌套 r.Route(...)，顺序扫描出现位置并追踪要跳过已深入的子块范围
  const skippedRanges = [];
  const inSkipped = (idx) => skippedRanges.some(([s, e]) => idx >= s && idx < e);

  // A) 查找 Inline RouteMount element: `{ Pattern: expr, Mount: func(r chi.Router) { ... } }`
  const rmInlineRe = /\{\s*Pattern\s*:/g;
  let rm;
  while ((rm = rmInlineRe.exec(body)) !== null) {
    const close = findMatchingDelim(body, rm.index, '{', '}');
    if (close < 0) continue;
    const inner = body.slice(rm.index, close + 1);
    const patMatch = inner.match(/^\{\s*Pattern\s*:\s*([^,\n}]+)/);
    const fnMatch = /\bMount\s*:\s*func\s*\([^)]*\)\s*\{/.exec(inner);
    if (patMatch && fnMatch) {
      const pre = evalStrExpr(patMatch[1].trim(), consts);
      if (pre) {
        const subOpen = rm.index + fnMatch.index + fnMatch[0].length - 1;
        const subClose = findMatchingDelim(body, subOpen, '{', '}');
        if (subClose > subOpen) {
          skippedRanges.push([subOpen, subClose + 1]);
          scanBlockRoutes(body.slice(subOpen + 1, subClose), [pre], consts, out, rel);
        }
      }
    }
  }

  // B) 查找 .Route(<expr>, func(...) { ... })
  const routeRe = /\.(?:Route)\s*\(/g;
  let rt;
  while ((rt = routeRe.exec(body)) !== null) {
    if (inSkipped(rt.index)) continue;
    const openParen = rt.index + rt[0].length - 1;
    const closeParen = findMatchingDelim(body, openParen, '(', ')');
    if (closeParen < 0) continue;
    const inner = body.slice(openParen + 1, closeParen);
    const fnMatch = /func\s*\([^)]*\)\s*\{/.exec(inner);
    if (!fnMatch) continue;
    const argExpr = inner.slice(0, fnMatch.index).replace(/,\s*$/, '').trim();
    const subPrefix = evalStrExpr(argExpr, consts);
    if (subPrefix === null) continue;
    const subOpen = openParen + 1 + fnMatch.index + fnMatch[0].length - 1;
    const subClose = findMatchingDelim(body, subOpen, '{', '}');
    if (subClose > subOpen) {
      skippedRanges.push([subOpen, subClose + 1]);
      const nextPrefixes = prefixes.map((p) => joinUrl(p, normalizeChiPath(subPrefix)));
      scanBlockRoutes(body.slice(subOpen + 1, subClose), nextPrefixes, consts, out, rel);
    }
  }

  // C) 扫描直接 .Get/.Post/.Put/.Delete/.Patch(<expr>, ...)
  const verbNames = VERBS.flatMap((v) => [v, v[0].toUpperCase() + v.slice(1), v.toUpperCase()]);
  const callRe = new RegExp(`\\.(` + verbNames.join('|') + `)\\s*\\(`, 'g');
  let cm;
  while ((cm = callRe.exec(body)) !== null) {
    if (inSkipped(cm.index)) continue;
    const verb = cm[1].toUpperCase();
    const openParen = cm.index + cm[0].length - 1;
    const closeParen = findMatchingDelim(body, openParen, '(', ')');
    if (closeParen < 0) continue;
    // 取第一个参数（跳过字符串与圆括号内的逗号）
    const args = body.slice(openParen + 1, closeParen);
    let commaIdx = -1;
    for (let k = 0; k < args.length; k++) {
      const ch = args[k];
      if (ch === '"' || ch === '`') {
        const q = ch;
        k++;
        while (k < args.length) {
          if (q === '"' && args[k] === '\\') { k += 2; continue; }
          if (args[k] === q) break;
          k++;
        }
        continue;
      }
      if (ch === ',') { commaIdx = k; break; }
    }
    const firstArg = (commaIdx >= 0 ? args.slice(0, commaIdx) : args).trim();
    const rawPath = evalStrExpr(firstArg, consts);
    if (!rawPath || !rawPath.startsWith('/')) continue;
    const p = normalizeChiPath(rawPath);
    for (const pre of prefixes) {
      out.push({ verb, path: joinUrl(pre, p), file: rel });
    }
  }
}

function parseGo() {
  const out = [];
  const pkgFiles = new Map();
  for (const f of walk(GO_DIR).filter((x) => x.endsWith('.go') && !x.endsWith('_test.go'))) {
    const dir = path.dirname(f);
    if (!pkgFiles.has(dir)) pkgFiles.set(dir, []);
    pkgFiles.get(dir).push(f);
  }

  for (const [dir, files] of pkgFiles.entries()) {
    const cleanFiles = files.map((f) => ({
      file: f,
      rel: path.relative(GO_DIR, f).replaceAll('\\', '/'),
      clean: stripCommentsAndNormalizeRaw(fs.readFileSync(f, 'utf8')),
    }));
    const consts = extractPkgConsts(cleanFiles);
    const mountBindings = collectMountBindings(cleanFiles, consts);

    // 展开包内 RouteMount 里匿名/方法挂载、以及路由函数调用包内子挂载 helper（如 Mount(r) → a.mountSub(sr)）
    const allFuncs = [];
    for (const { clean, rel } of cleanFiles) {
      for (const fn of splitTopLevelFuncs(clean)) {
        allFuncs.push({ ...fn, rel });
      }
    }
    const funcMap = new Map(allFuncs.map((f) => [f.name, f]));
    // 传递子挂载 helper 前缀：若函数 A 拥有 prefixes 且体中调用 `.mountXxx(`，将 A 的 prefixes（含 r.Route 子前缀）传播
    const visitedCalls = new Set();
    const propagate = (fn, prefixes) => {
      scanBlockRoutes(fn.body, prefixes, consts, out, fn.rel);
      const callRe = /\b(?:[A-Za-z0-9_().]*\.)?(Mount[A-Za-z0-9_]*|mount[A-Za-z0-9_]*)\s*\(/g;
      let m;
      while ((m = callRe.exec(fn.body)) !== null) {
        const sub = funcMap.get(m[1]);
        if (!sub) continue;
        const key = `${sub.name}@${prefixes.join(',')}`;
        if (visitedCalls.has(key)) continue;
        visitedCalls.add(key);
        propagate(sub, prefixes);
      }
    };

    for (const fn of allFuncs) {
      let prefixes = mountBindings.has(fn.name) ? [...mountBindings.get(fn.name)] : null;
      if (!prefixes) {
        prefixes = fn.rel.startsWith('internal/kernel/')
          ? ['/api/admin/plugins']
          : [''];
      }
      propagate(fn, prefixes);
    }
  }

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
  const norm = (p) => p.replaceAll(/\{[^/}]+\}/g, '{}').toLowerCase();
  const n = norm(dotnetPath);
  return goPaths.some((g) => norm(g) === n);
}

const update = process.argv.includes('--update-baseline');
let baseline;
if (update) {
  const dotnet = parseDotnet();
  fs.mkdirSync(path.dirname(BASELINE), { recursive: true });
  fs.writeFileSync(BASELINE, JSON.stringify(dotnet, null, 2));
  console.log(`基线已更新：${dotnet.length} 个端点 → ${path.relative(ROOT, BASELINE)}`);
  baseline = dotnet;
} else {
  baseline = JSON.parse(fs.readFileSync(BASELINE, 'utf8'));
}
const goRoutes = parseGo();

const missing = baseline.filter((e) => !pathMatches(e.path, goRoutes.filter((g) => g.verb === e.verb).map((g) => g.path)));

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
