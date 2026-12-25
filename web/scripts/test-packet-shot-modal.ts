// P0-1：PacketShotModal 必须挂在 Radix Dialog 栈上，而不是裸 fixed div。
// 下层 Sheet/Dialog 会把 body.pointerEvents 置为 none 并在 document capture 阶段抢 ESC；
// 只有走 Radix Portal/Content 才能拿到焦点陷阱、pointer-events-auto 与 ESC 单层关闭。
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";

const shot = fs.readFileSync(path.resolve(__dirname, "../src/components/packet-shot-modal.tsx"), "utf8");

// Radix 模态结构齐全
assert.ok(shot.includes('from "@radix-ui/react-dialog"'), "必须使用 @radix-ui/react-dialog");
assert.match(shot, /<DialogPrimitive\.Root\s+open=\{open\}/, "Root 必须由 open 驱动");
assert.match(
  shot,
  /onOpenChange=\{\(nextOpen\) => \{\s*if \(!nextOpen\) onClose\(\);/,
  "ESC/外部关闭须经 onClose 单层关闭",
);
assert.ok(shot.includes("<DialogPrimitive.Portal>"), "Portal 缺失：内容会被下层模态的 pointer-events 屏蔽");
assert.ok(shot.includes("<DialogPrimitive.Overlay"), "Overlay 缺失");
assert.ok(shot.includes("<DialogPrimitive.Content"), "Content 缺失");
assert.ok(shot.includes("pointer-events-auto"), "Content 必须带 pointer-events-auto");
assert.ok(shot.includes('aria-modal="true"'), "Content 必须带 aria-modal");
assert.ok(shot.includes('role="dialog"'), 'Content 必须带 role="dialog"');

// 不得残留裸 fixed div 根节点或自抢 ESC 的 window 监听器
assert.ok(!/<div\s+className="fixed inset-0 z-\[60\]/.test(shot), "不得再返回裸 fixed 全屏 div");
assert.ok(!shot.includes('addEventListener("keydown"'), "不得自行监听 window ESC（会连关下层模态）");

// 保留既有 API 与搜索/命中计数语义（调用点无需改动）
for (const token of [
  "export interface PacketShotHeader",
  "onClose: () => void",
  "onSearchTermChange?: (term: string) => void",
  "countMatches(",
  "React.useMemo(",
  "<HttpCodeBlock",
  "<XIcon",
]) {
  assert.ok(shot.includes(token), `截图模态既有语义丢失：${token}`);
}

console.log("P0-1 PacketShotModal Radix 模态护栏通过");
