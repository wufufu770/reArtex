#!/usr/bin/env python3
"""stall_lint.py — 确定性卡死/错误分支静态检查（只读，零外部依赖）。

检查项（调研 §4.3 L1-L5）：
  L1 钩子链完备性：engine.go 必须同时挂 BudgetRunner / LoopGuardRunner / IdleStopRunner
  L2 阈值有界性：stagnation_* 设置读取必须走有界夹取
  L3 错误分支不得只 log（限关键卡死防护文件）
  L4 *sql.Rows 不得丢弃（禁止 `if _, err := ...Query(`）
  L5 锁命名约定：注释「持 stagnationMu」的函数名以 Locked 结尾
"""
import pathlib
import re
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
errors = []


def read(rel):
    return (ROOT / rel).read_text(encoding="utf-8", errors="ignore")


def check_l1():
    src = read("server/engine.go")
    for sym in ("BudgetRunner", "LoopGuardRunner", "IdleStopRunner"):
        if sym not in src:
            errors.append(f"L1: server/engine.go 缺 {sym}")


def check_l2():
    src = read("server/progress_stall.go")
    if "readBoundedIntSetting" not in src:
        errors.append("L2: progress_stall.go 缺有界阈值读取 readBoundedIntSetting")


def check_l3():
    for rel in ("server/selfheal.go", "server/progress_stall.go"):
        lines = read(rel).splitlines()
        for i, line in enumerate(lines):
            if "log.Printf" in line and i > 0 and "err != nil" in lines[i - 1]:
                ctx = "\n".join(lines[max(0, i - 3):i + 3])
                if "no-action:" in ctx:
                    continue
                if not any(k in ctx for k in ("atomic.", "Add(", "Append", "fail", "return", "Pause")):
                    errors.append(f"L3: {rel}:{i+1} 错误分支只 log（需计数/审计/暂停或标注 no-action）")


def check_l4():
    for p in (ROOT / "server").glob("*.go"):
        if p.name.endswith("_test.go"):
            continue
        text = p.read_text(encoding="utf-8", errors="ignore")
        for m in re.finditer(r"^\s*if\s+_, err\s*:=\s*\w+\.Query\(", text, re.M):
            line = text[:m.start()].count("\n") + 1
            errors.append(f"L4: server/{p.name}:{line} 丢弃 *sql.Rows（用 QueryRow 或_CLOSE）")


def check_l5():
    src = read("server/engine.go")
    for m in re.finditer(r"//[^\n]*持\s+stagnationMu[^\n]*\n\s*func\s+(?:\([^)]*\)\s+)?(\w+)\(", src):
        name = m.group(1)
        if not name.endswith("Locked"):
            errors.append(f"L5: {name} 注释声明持 stagnationMu 但函数名缺 Locked 后缀")


def main():
    check_l1()
    check_l2()
    check_l3()
    check_l4()
    check_l5()
    if errors:
        for e in errors:
            print("stall_lint:", e, file=sys.stderr)
        return 1
    print("stall_lint: 5 checks passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())
