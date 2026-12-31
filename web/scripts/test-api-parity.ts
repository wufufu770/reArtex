// API-PARITY-1：前后端 API 对齐确定性测试（CI `npm run test:guards`）。
// 双向门禁：
//   1) 前端调用但后端未注册的路径 → 失败（UI 显示/调用了不存在的功能）；
//   2) 后端已注册但前端 0 引用且未在显式白名单登记的路径 → 失败（后端有功能前端无入口）。
// 白名单 `api-parity-allowlist.txt` 每条必须写理由；新增后端路由若不给前端入口、
// 又不登记理由，CI 即红。

import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import ts from "typescript";

const repo = path.resolve(__dirname, "../..");
const serverDir = path.join(repo, "server");
const webSrc = path.join(repo, "web/src");
const allowFile = path.join(__dirname, "api-parity-allowlist.txt");

const QUERY_VARS = new Set([
  "qs", "suffix", "state", "contextTask", "contextTaskId", "status", "force",
  "query", "params", "q", "s", "tab", "page", "size",
  "tq", "tqs",
]);

function isQueryExpr(text: string): boolean {
  const head = text.trim().split(/[\s(]/)[0];
  return QUERY_VARS.has(text) || QUERY_VARS.has(head) || text.includes("?") || text.startsWith("?");
}

function normalize(raw: string): string {
  let out = "";
  for (let i = 0; i < raw.length; ) {
    if (raw[i] === "$" && raw[i + 1] === "{") {
      let depth = 1;
      let j = i + 2;
      while (j < raw.length && depth > 0) {
        if (raw[j] === "$" && raw[j + 1] === "{") { depth += 1; j += 2; }
        else if (raw[j] === "}") { depth -= 1; j += 1; }
        else j += 1;
      }
      const expr = raw.slice(i + 2, j - 1).trim();
      // 只有位于路径段起点或 '/' 之后的插值才是路径参数；紧贴文字末尾的
      // 插值（如 `/tasks${qs}`）是查询参数拼接，不产生路径段。
      const atSegmentStart = out.length === 0 || out.endsWith("/");
      if (atSegmentStart && !QUERY_VARS.has(expr) && !expr.includes("?") && !expr.startsWith("?")) out += "{}";
      i = j;
    } else {
      out += raw[i];
      i += 1;
    }
  }
  const noQuery = out.split("?")[0].replace(/\{[^}]+\}/g, "{}").replace(/(?<!\/)\{\}/g, "").replace(/\/+/g, "/").replace(/\/+$/, "");
  return noQuery.startsWith("/api") ? noQuery : `/api${noQuery}`;
}

function collectBackend(): Set<string> {
  const routes = new Set<string>();
  for (const entry of fs.readdirSync(serverDir, { withFileTypes: true })) {
    if (!entry.isFile() || !entry.name.endsWith(".go") || entry.name.endsWith("_test.go")) continue;
    const src = fs.readFileSync(path.join(serverDir, entry.name), "utf8");
    const bases = new Map<string, string>();
    for (const m of src.matchAll(/^\s*(\w+)\s*:?=\s*"(\/api\/[^"]+)"/gm)) bases.set(m[1], m[2]);
    for (const m of src.matchAll(/(HandleFunc|Handle)\(/g)) {
      const isPlainHandle = m[1] === "Handle";
      let i = m.index + m[0].length;
      let depth = 1;
      while (i < src.length && depth > 0) {
        if (src[i] === "(") depth += 1;
        else if (src[i] === ")") depth -= 1;
        i += 1;
      }
      const call = src.slice(m.index + m[0].length, i - 1);
      let d = 0;
      let cut = call.length;
      for (let k = 0; k < call.length; k += 1) {
        if (call[k] === "(") d += 1;
        else if (call[k] === ")") d -= 1;
        else if (call[k] === "," && d === 0) { cut = k; break; }
      }
      let val = "";
      for (const rawPart of call.slice(0, cut).split("+")) {
        const seg = rawPart.trim();
        if (seg.startsWith('"') && seg.endsWith('"')) val += seg.slice(1, -1);
        else if (bases.has(seg)) val += bases.get(seg);
      }
      const trimmed = val.trim();
      const mm = /^(GET|POST|PUT|PATCH|DELETE)\s+(\/api\/.+)$/.exec(trimmed);
      if (mm) routes.add(normalize(mm[2]));
      else if (!isPlainHandle && trimmed.startsWith("/api/")) routes.add(normalize(trimmed)); // 无方法限制注册
    }
    // side_questions.go 的循环注册：mux.HandleFunc(methodVar + "/api/...")
    for (const m of src.matchAll(/mux\.HandleFunc\(\s*(\w+)\s*\+\s*"\s*(\/api\/[^"]+)"/g)) {
      for (const method of ["GET", "POST", "DELETE"]) {
        void method;
        routes.add(normalize(m[2]));
      }
    }
  }
  return routes;
}

// 前端按动作变量拼接的少量路径按后端实际动作集合展开（严格等值断言，不做前缀模糊放行）。
const DYNAMIC_ACTION_EXPANSION: Record<string, string[]> = {
  "/api/monitor/findings/{}/{}": ["/ignore", "/rejudge", "/reproduce"],
  "/api/personal/delegations/{}/{}": ["/cancel", "/flag", "/pause", "/resume"],
};

const HELPERS = new Set(["ts", "ti", "tr", "to", "tn", "get", "post", "put", "patch", "del", "http", "httpRequest", "fetch", "sseUrl"]);

function exprToPath(expr: ts.Expression): string | null {
  if (ts.isStringLiteral(expr) || ts.isNoSubstitutionTemplateLiteral(expr)) return expr.text;
  if (ts.isTemplateExpression(expr)) {
    let out = expr.head.text;
    for (const span of expr.templateSpans) {
      const text = span.expression.getText();
      // 插值后紧跟 '/' ⇒ 必为路径段；否则按查询串变量/问号表达式判定。
      // 插值后是 '/' 或 '?' 或直接结束 ⇒ 该插值是路径段；若插值本身含 '?'
      // 且后面直接结束（如 `${qs ? ...}`）才是查询拼接。
      const isPathParam = span.literal.text.startsWith("/") || span.literal.text.startsWith("?") ||
        span.literal.text === "" ||
        (!isQueryExpr(text) && !span.literal.text.includes("?"));
      out += isPathParam ? "{}" : "";
      out += span.literal.text;
    }
    return out;
  }
  return null;
}

function addFrontendPath(paths: Set<string>, p: string) {
  const expansions = DYNAMIC_ACTION_EXPANSION[p];
  if (expansions) {
    for (const suffix of expansions) paths.add(p.slice(0, -3) + suffix); // 去掉末尾 '/{}'
  } else {
    paths.add(p);
  }
}

function collectFrontend(): Set<string> {
  const paths = new Set<string>();
  function walk(dir: string) {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const p = path.join(dir, entry.name);
      if (entry.isDirectory()) {
        if (entry.name === "mock") continue;
        walk(p);
        continue;
      }
      if (!/\.(ts|tsx)$/.test(entry.name)) continue;
      const text = fs.readFileSync(p, "utf8");
      const sf = ts.createSourceFile(p, text, ts.ScriptTarget.Latest, true);
      const visit = (node: ts.Node) => {
        if (ts.isCallExpression(node)) {
          const callee = node.expression.getText(sf).split(".").pop() ?? "";
          if (HELPERS.has(callee) && node.arguments.length > 0) {
            const raw = exprToPath(node.arguments[0]);
            if (raw && raw.startsWith("/") && !raw.startsWith("//") && !raw.startsWith("/function") &&
                !["/login", "/setup", "/dashboard"].includes(raw)) {
              addFrontendPath(paths, normalize(raw));
            }
          }
        }
        if (ts.isStringLiteral(node) && node.text.startsWith("/api/")) addFrontendPath(paths, normalize(node.text));
        if (ts.isNoSubstitutionTemplateLiteral(node) && node.text.startsWith("/api/")) addFrontendPath(paths, normalize(node.text));
        ts.forEachChild(node, visit);
      };
      visit(sf);
    }
  }
  walk(webSrc);
  return paths;
}

function loadAllowlist(): Map<string, string> {
  const out = new Map<string, string>();
  if (!fs.existsSync(allowFile)) return out;
  for (const line of fs.readFileSync(allowFile, "utf8").split("\n")) {
    const trimmed = line.trim();
    if (!trimmed || trimmed.startsWith("#")) continue;
    const [p, ...rest] = trimmed.split("|");
    assert.ok(p && rest.join("|").trim(), `白名单条目缺理由: ${trimmed}`);
    out.set(p.trim(), rest.join("|").trim());
  }
  return out;
}

const backend = collectBackend();
const frontend = collectFrontend();
const allow = loadAllowlist();

const missingBackend = [...frontend].filter((p) => p !== "/api" && !backend.has(p)).sort();
const missingFrontend = [...backend].filter((p) => !frontend.has(p) && !allow.has(p)).sort();
const staleAllow = [...allow.keys()].filter((p) => !backend.has(p)).sort();

if (process.argv.includes("--dump")) {
  console.log(`backend=${backend.size} frontend=${frontend.size} allowed=${allow.size}`);
  console.log("=== FE_ONLY ===");
  for (const p of missingBackend) console.log(p);
  console.log("=== BE_ONLY ===");
  for (const p of [...backend].filter((p) => !frontend.has(p)).sort()) console.log(p);
}

assert.equal(missingBackend.length, 0, `前端调用了后端不存在的 API:\n${missingBackend.join("\n")}`);
assert.equal(missingFrontend.length, 0, `后端有功能但前端无入口且未登记白名单理由:\n${missingFrontend.join("\n")}`);
assert.equal(staleAllow.length, 0, `白名单含已失效路径（请清理）:\n${staleAllow.join("\n")}`);

console.log(`API 对齐通过：后端 ${backend.size} 路径 / 前端 ${frontend.size} 路径 / 显式内部白名单 ${allow.size} 条`);
