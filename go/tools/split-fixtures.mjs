#!/usr/bin/env node
// 黄金夹具拆分工具：把 dotnet exporter 的 proto-core-fixture.json 按「名称 / kind」拆成
// go/test/fixtures/dotnet-*.json（1 空格缩进、无尾换行，与既有文件字节一致）。
//
// 用法：
//   node go/tools/split-fixtures.mjs <proto-core-fixture.json> [--check] [--all]
//     --check  只比对不写入；确定性文件有差异以非零码退出
//     --all    连「含随机字段」的历史夹具（proto-*：响应 id / created 每次导出都不同）也覆盖写入
//
// 默认只写确定性文件（codexoauth / codexmodels / decimal）；proto-* 已冻结，仅报告不覆盖——
// 否则每次重新导出都会让随机 id 产生无意义的夹具 diff（Go 侧 golden 测试对这些字段做了归一）。
//
// 为什么不直接 JSON.parse 后写文件：超过 2^53 的整数（如 double 位模式 int64）经 JS number
// 往返会被悄悄四舍五入。这里用 reviver 的 context.source 把不安全整数原样保留（JSON.rawJSON）。

import { readFileSync, writeFileSync, existsSync, rmSync } from 'node:fs';
import { gzipSync, gunzipSync } from 'node:zlib';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const here = dirname(fileURLToPath(import.meta.url));
const fixturesDir = resolve(here, '..', 'test', 'fixtures');

// 拆分规则：按顺序匹配 name（先具体后泛化）；都不命中 → 报错（规则漏了新样本，不能静默丢弃）。
// 规则由既有夹具反推并以样本数核对（2026-12-01）。
const coreNames = new Set([
  'openai_passthrough_stream', 'responses_passthrough', 'anthropic_passthrough',
  'reasoning_openai_high', 'reasoning_anthropic_high', 'reasoning_responses_low',
  'normalize_codex', 'compat_rules_mixed', 'compat_scope_passthrough_skip',
]);
const byNamePrefix = [
  [/^codexjwt_|^codexcred_|^codexusage_|^codexlabel_|^codexrefuse_|^codexoauth_/, 'dotnet-codexoauth.json'],
  [/^cvtext_|^codexcatalog_|^codexmodels_|^codexversion_|^codexperiod_/, 'dotnet-codexmodels.json'],
  [/^codex_/, 'dotnet-proto-codex.json'],
  [/^gem_/, 'dotnet-proto-gemini.json'],
  [/^(a2resp|resp2a|resp_a2resp|resp_resp2a|stream_a2resp|stream_resp2a)/, 'dotnet-proto-a2r.json'],
  [/^o2a_|^a2o_|^resp_o2a|^resp_a2o|^stream_o2a/, 'dotnet-proto-oa.json'],
  [/^(c2r_|r2c_|resp_c2r|resp_r2c|stream_c2r|stream_r2c)/, 'dotnet-proto-resp.json'],
];
// 按 kind 前缀（与名称无关的纯函数向量）。
const byKindPrefix = [
  [/^decr_/, 'dotnet-decimal-random.json'], [/^dec_/, 'dotnet-decimal.json'], [/^pricing_/, 'dotnet-pricing.json'], [/^vendor_/, 'dotnet-vendor.json'], [/^dbtime_/, 'dotnet-dbtime.json'],
];

// 样本 → 目标文件列表（历史布局：9 条 core 样本同时进 proto-core 与 proto-resp）。
function targets(sample) {
  const kind = String(sample.kind ?? '');
  for (const [re, file] of byKindPrefix) {
    if (re.test(kind)) return [file];
  }
  const name = String(sample.name ?? '');
  if (coreNames.has(name)) return ['dotnet-proto-core.json', 'dotnet-proto-resp.json'];
  for (const [re, file] of byNamePrefix) {
    if (re.test(name)) return [file];
  }
  throw new Error(`拆分规则未覆盖的样本：name=${name} kind=${kind}（请在 byNamePrefix 补规则）`);
}

const [, , input, ...flags] = process.argv;
if (!input) {
  console.error('用法：node split-fixtures.mjs <proto-core-fixture.json> [--check] [--all]');
  process.exit(2);
}
const check = flags.includes('--check');
const writeAll = flags.includes('--all');
// 大体量差分向量：压缩存储（<文件名>.gz，内容为紧凑 JSON），避免夹具目录膨胀。
const gzipped = new Set(['dotnet-decimal-random.json']);
// 含随机字段的历史夹具：默认不覆盖。
const isFrozen = (file) => file.startsWith('dotnet-proto-') && !writeAll;

// 不安全整数 → 原样数字字面量。
const samples = JSON.parse(readFileSync(input, 'utf8'), (_key, value, context) => {
  if (typeof value === 'number' && Number.isInteger(value) && !Number.isSafeInteger(value) && context?.source) {
    return JSON.rawJSON(context.source);
  }
  return value;
});

const groups = new Map();
for (const s of samples) {
  for (const file of targets(s)) {
    if (!groups.has(file)) groups.set(file, []);
    groups.get(file).push(s);
  }
}

let diffs = 0;
const report = [];
for (const [file, list] of [...groups].sort()) {
  const packed = gzipped.has(file);
  const text = JSON.stringify(list, ...(packed ? [] : [null, 1]));
  const out = join(fixturesDir, file + (packed ? '.gz' : ''));
  const same = existsSync(out) && (packed ? gunzipSync(readFileSync(out)).toString('utf8') : readFileSync(out, 'utf8')) === text;
  let mark = '=';
  if (!same) {
    if (isFrozen(file)) {
      mark = '≠(冻结)';
    } else {
      diffs++;
      mark = '≠';
      if (!check) {
        writeFileSync(out, packed ? gzipSync(Buffer.from(text)) : text);
        if (packed) {
          // 压缩存储的文件：清理之前可能留下的未压缩同名文件。
          rmSync(join(fixturesDir, file), { force: true });
        }
        mark = '≠→写入';
      }
    }
  }
  report.push(`${mark} ${file}  ${list.length} 样本`);
}
console.log(report.join('\n'));
console.log(`合计 ${samples.length} 样本 → ${groups.size} 个文件；确定性文件差异 ${diffs} 个` +
  (check ? '（未写入）' : writeAll ? '' : '；proto-* 冻结未覆盖'));
if (check && diffs) process.exit(1);
