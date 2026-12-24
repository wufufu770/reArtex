// FINDING-ID-CONSISTENCY-1：静态护栏——禁止把 exploration_nodes.id 当成
// findings 详情 id 拼进 URL（两套 BIGSERIAL 空间不共用）。
// 纯 node assert + fs，零外部依赖；用 ts-node 跑。

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const root = path.resolve(__dirname, "../src");
const hits: { file: string; line: string }[] = [];
const bad: { file: string; line: string }[] = [];

function walk(dir: string) {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const p = path.join(dir, entry.name);
    if (entry.isDirectory()) walk(p);
    else if (entry.name.endsWith(".tsx") || entry.name.endsWith(".ts")) {
      const lines = fs.readFileSync(p, "utf8").split("\n");
      lines.forEach((line) => {
        if (line.includes("/function/findings/detail?id=")) {
          hits.push({ file: path.relative(root, p), line: line.trim() });
          if (/finding_id\s*\|\|\s*(selected\.)?id\b/.test(line)) {
            bad.push({ file: path.relative(root, p), line: line.trim() });
          }
        }
      });
    }
  }
}

walk(root);
assert.ok(hits.length > 0, "未找到任何详情 URL 构造点，护栏失效");
assert.equal(bad.length, 0, `存在把节点 id 当详情 id 的回退：${JSON.stringify(bad)}`);
console.log(`finding detail URL 护栏通过（${hits.length} 处构造点，0 处节点 id 回退）`);
