// HTTP 报文渲染性能回归：锁定 Markup 语法扫描为线性 indexOf 实现，
// 并验证 200 KB '<a' 无闭合串不会触发平方级正则回溯；同时守住 DOM 行数/加载上限护栏。
// 纯 node assert + typescript.transpileModule，零额外依赖。

import ts from "typescript";

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const root = path.resolve(__dirname, "../src");
const codeBlockPath = path.join(root, "components/http-code-block.tsx");
const viewerPath = path.join(root, "components/traffic-evidence-viewer.tsx");
const shotPath = path.join(root, "components/packet-shot-modal.tsx");

const codeBlock = fs.readFileSync(codeBlockPath, "utf8");
const viewer = fs.readFileSync(viewerPath, "utf8");
const shot = fs.readFileSync(shotPath, "utf8");

assert.ok(!codeBlock.includes("const tags =") && !codeBlock.includes("matchAll(tags)"), "禁止恢复贪婪正则 token 化");
assert.ok(codeBlock.includes('body.indexOf("<", cursor)'), "标记扫描必须用 indexOf 线性推进");
assert.ok(codeBlock.includes('body.indexOf(">", p + 1)'), "标签闭合必须用 indexOf 线性定位");
assert.ok(codeBlock.includes("SYNTAX_LINE_LIMIT = 8 * 1024"), "缺少单行 8 KiB 跳过阈值");
assert.ok(codeBlock.includes("MAX_RENDER_LINES = 2000"), "缺少 2000 行 DOM 上限");
assert.ok(codeBlock.includes("展开全部行") && codeBlock.includes("下载完整正文"), "缺少展开/下载入口");
assert.ok(viewer.includes("BODY_PREVIEW_LIMIT = 1024 * 1024"), "加载更多正文缺少 1 MiB 上限");
assert.ok(viewer.includes("正文预览已达 1 MiB 上限"), "缺少达到上限后的下载提示");
assert.ok(shot.includes("React.useMemo") && shot.includes("[req, resp, query]"), "PacketShotModal hits 未 memo 化");

// 提取实际交付的 tokenizeMarkup 实现并编译执行，避免测试镜像与组件源码漂移。
const thresholdMatch = /const SYNTAX_LINE_LIMIT = (\d+ \* 1024)/.exec(codeBlock);
assert.ok(thresholdMatch, "无法解析 SYNTAX_LINE_LIMIT");
const start = codeBlock.indexOf("export function tokenizeMarkup(");
const end = codeBlock.indexOf("function MarkupBody(", start);
assert.ok(start > 0 && end > start, "无法定位 tokenizeMarkup");
const fnSource = codeBlock.slice(start, end).trim();
const compiled = ts.transpileModule(`const SYNTAX_LINE_LIMIT = ${thresholdMatch[1]};\n${fnSource}`, {
  compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 },
}).outputText;
const tokenizeMarkup: (body: string) => Array<{ text: string; isTag: boolean }> = new Function(
  "exports",
  `${compiled}\nreturn exports.tokenizeMarkup;`,
)({});

// 200 KB '<a' 重复串（无 '>'）——旧正则在此输入上会平方回溯卡死主线程。
const pathological = "<a".repeat(100_000);
assert.equal(pathological.length, 200_000);
const t0 = performance.now();
const tokens = tokenizeMarkup(pathological);
const elapsed = performance.now() - t0;
assert.equal(tokens.length, 1, "超阈值长行应直接作为单段纯文本返回");
assert.equal(tokens[0].isTag, false);
assert.equal(tokens[0].text, pathological);
assert.ok(elapsed < 500, `200 KB '<a' 串扫描耗时 ${elapsed.toFixed(1)} ms，疑似回溯`);

// 常规 XML/HTML：标签、注释、文本与非标签 '<' 均按线性规则正确切分。
const sample = tokenizeMarkup('<div class="x">hi</div><!-- c -->a < b');
assert.deepEqual(
  sample.map((t) => [t.text, t.isTag]),
  [
    ['<div class="x">', true],
    ["hi", false],
    ["</div>", true],
    ["<!-- c -->", true],
    ["a < b", false],
  ],
);
// 未闭合标签不回溯，余下整体纯文本。
const unclosed = tokenizeMarkup(`${"hello <a ".repeat(100)}<a`);
assert.equal(unclosed[unclosed.length - 1].isTag, false);

console.log(`HTTP 报文渲染性能回归通过（200 KB '<a' 耗时 ${elapsed.toFixed(2)} ms，DOM/加载上限护栏齐全）`);
