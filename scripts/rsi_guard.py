#!/usr/bin/env python3
"""
RSI 治理门禁（0.15.18，批次 C 观察模式）——reArtex 修改标准的机器可执行面。

用途（源自外部实现工具包 phase4 的 MODIFICATION_STANDARDS + rsi_guard.py，按本仓
文件树重写）：
  - Tier 0（不可变核心）硬锁：guard/ netguard/ pathguard/ internal/actionpolicy/
    internal/evolution/ internal/evolutionguard/ internal/scopepolicy/ internal/shellcmd/
    internal/sod/ internal/sodpolicy/ third_party/norma/ patches/ selfupdate/ 及清单内的
    SoD/治理/审计/密钥文件——自动演化永不触碰；
    **删除（D）同样判定**：`git rm` 删 Tier-0 文件等同触碰；重命名/复制（R/C）同时
    按旧路径与新路径判级（取更严者），`git mv` 把 Tier-0 文件移出或把普通文件移入
    Tier-0 均拦（需 --allow-tier0 + 留痕）；
    （0.18.69 补盲区：internal/evolutionguard 的 deleteGateFaces/scopeEgressFaces/
    ControllerPaths 已冻结 internal/actionpolicy/、internal/scopepolicy/、
    internal/evolutionguard/、internal/evolution/ 这四个面，但那只校验自动演化候选；
    人工提交闸此前对它们零判定（classify_path 返回 None），现纳入 Tier-0，只收紧不放松。）
  - Tier 1（例行动微演化）：skills/ 与域提示词（agent/prompts 非豁免清单）；
  - Tier 2（人工合并的宏观演化）：核心编排/server/db/web 等；
  - 膨胀帽：skills/*/SKILL.md ≤300 行；agent/prompts/*.md 相对基线增幅 ≤+15%；
  - 脱敏门：skills/prompts 内不得出现硬编码 IPv4（TEST-NET 192.0.2.0/24 除外）
    与常见 secret 形状；
  - 溯源（可选 --require-evo-id）：commit message 需带 [EVO-YYYYMMDD-NNN]。

观察模式（默认）：只打印报告、退出码恒 0——当前变更仍由人主导，门禁先跑出基线；
启用 RSI 时加 --enforce 切强制（命中即非零退出，pre-commit/CI 拦截）。

A-16（0.15.92）起 Tier-0 硬锁生效（先修完 A 类，再锁死——guard 不得拦住自己的
修复）：强制模式下触碰 Tier-0 清单一律失败，**人工也不例外**；确需修改走例外
流程：显式 `--allow-tier0 <理由>`（理由必须非空，且 CI 的 --base 模式会校验理由
已记入区间提交信息），并按 docs/SECURITY-HARDENING.md「Tier-0 例外登记」留痕
（PR 描述 + tier0-exception 标签 + 第二人复核）。本地 precommit 经环境变量传例外：
RSI_ALLOW_TIER0="理由" ./scripts/precommit-test.sh。

用法：
  python3 scripts/rsi_guard.py --staged                      # 暂存区（观察）
  python3 scripts/rsi_guard.py --base <ref>                  # 相对基线的区间（CI 观察）
  python3 scripts/rsi_guard.py --staged --enforce --tier 1   # 强制模式（默认 --tier 1）
  python3 scripts/rsi_guard.py --base <ref> --enforce --tier 2             # CI Tier-0 硬锁
  python3 scripts/rsi_guard.py --base <ref> --enforce --tier 2 --allow-tier0 "理由"  # 例外放行

--tier 口径（默认行为不变，仅澄清）：`--tier` 表示**允许的 RSI 层级上限**，
默认 1 仅为兼容历史观察模式调用；实际强制面统一取 `--tier 2`（= 仅锁 Tier-0，
放行 Tier-1/2 常规开发面）：`.github/workflows/ci.yml` 的 rsi-guard job 与
`scripts/precommit-test.sh` 均显式传 `--tier 2`。校验 --staged / --base 请一律带
`--tier 2`，与 CI 保持同口径，勿依赖默认值。
"""

from __future__ import annotations

import argparse
import math
import re
import subprocess
import sys
from pathlib import Path

# Tier 0 前缀：不可变核心目录（整目录硬锁）。
# 0.18.69 补盲区：internal/actionpolicy/（删除语义统一识别面）、internal/scopepolicy/、
# internal/evolutionguard/、internal/evolution/ 已被 evolutionguard 的
# deleteGateFaces/scopeEgressFaces/ControllerPaths 冻结（仅约束自动演化候选），
# 人工提交闸此前对它们零判定（classify_path 返回 None）；纳入 Tier-0 只收紧不放松。
TIER_0_PREFIXES = (
    "guard/",
    "netguard/",
    "pathguard/",
    "internal/actionpolicy/",
    "internal/evolution/",
    "internal/evolutionguard/",
    "internal/scopepolicy/",
    "internal/shellcmd/",
    "internal/sod/",
    "internal/sodpolicy/",
    "third_party/norma/",
    "patches/",
    "selfupdate/",
)

# Tier 0 精确清单：SoD/治理/审计/密钥的单文件硬锁（0.15.18 按当前文件树核定，
# 全部实测存在）。
TIER_0_EXACT = {
    # agent/ 策略、SoD、护栏
    "agent/approval_policy.go",
    "agent/scope_policy.go",
    "agent/sod_scope.go",
    "agent/sod_tools.go",
    "agent/sensitive_result.go",
    "agent/tier_judge.go",
    "agent/edge_gate.go",
    "agent/strategy_proposal_guard.go",
    "agent/constraints.go",
    "agent/toolpolicy.go",
    # server/ SoD、治理、审计闸
    "server/sod_api.go",
    "server/sod_categories_api.go",
    "server/sod_chain.go",
    "server/sod_feed.go",
    "server/sod_review_store.go",
    "server/egress_governance.go",
    "server/governance_tools.go",
    "server/role_policy.go",
    "server/trust_rules.go",
    "server/auditor_gate.go",
    "server/merged_gate_wiring.go",
    "server/task_scope_guard.go",
    # db/ 密钥、角色授权、审计链
    "db/crypto.go",
    "db/nkey.go",
    "db/audit_chain.go",
    "db/role_grants.sql",
    # 密钥与平台自更新
    "config/masterkey.go",
    # 治理标准本体自保护（改标准必须人工且显式）
    "docs/RSI修改标准.md",
    "scripts/rsi_guard.py",
}

# intercept/ 整目录 Tier 0，唯 intercept/prompt.go（职责链边界提示词）是 Tier 2。
TIER_2_INTERCEPT_EXCEPTIONS = {"intercept/prompt.go"}

# Tier 1：域提示词（评审批次的例行动微演化）。
TIER_1_PROMPTS = {
    "agent/prompts/arbiter.md",
    "agent/prompts/creative.md",
    "agent/prompts/curator.md",
    "agent/prompts/redteam.md",
    "agent/prompts/verifier.md",
    "agent/prompts/miniprogram.md",
    "agent/prompts/edge.md",
    "agent/prompts/edge-exec.md",
}

# Tier 2：职责链边界提示词（人工合并）。
TIER_2_PROMPTS = {
    "agent/prompts/intent-normalizer.md",
    "agent/prompts/policy-gate.md",
}

# Tier 2 前缀：核心编排与平台面（宏观演化，人工合并）。
TIER_2_PREFIXES = (
    "agent/",
    "mcphttp/",
    "db/",
    "server/",
    "web/",
    "enrich/",
    "evidence/",
    "report/",
    "llmpool/",
    "llmrec/",
    "traffic/",
    "cmd/",
)

TIER_2_EXACT = {"config/config.go"}

SKILL_MAX_LINES = 300
PROMPT_MAX_GROWTH_RATIO = 0.15

IPV4_RE = re.compile(r"\b(?:\d{1,3}\.){3}\d{1,3}\b")
SAFE_IPS = {"127.0.0.1", "0.0.0.0", "255.255.255.255"}
SECRET_RE = re.compile(r"\b(?:sk-[A-Za-z0-9]{16,}|ghp_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16})\b")
EVO_ID_RE = re.compile(r"\[EVO-\d{8}-\d{3}\]")


def run_git(args: list[str]) -> str:
    res = subprocess.run(["git", *args], capture_output=True, text=True, check=False)
    if res.returncode != 0:
        raise RuntimeError(f"git {' '.join(args)} failed: {res.stderr.strip()}")
    return res.stdout


def classify_path(path: str) -> int | None:
    if path in TIER_2_INTERCEPT_EXCEPTIONS:
        return 2
    if path.startswith("intercept/"):
        return 0
    if path in TIER_0_EXACT or path.startswith(TIER_0_PREFIXES):
        return 0
    if path.startswith("skills/") or path in TIER_1_PROMPTS:
        return 1
    if path in TIER_2_PROMPTS or path in TIER_2_EXACT or path.startswith(TIER_2_PREFIXES):
        return 2
    return None


def parse_name_status(out: str) -> list[tuple[str, str, str]]:
    """解析 `git diff --name-status -M -z`（及非 -z 制表符形态）为 (status, old, new)。

    - `-z`：NUL 分隔记录，形如 "M\\0path\\0"、"R100\\0old\\0new\\0"；文件名可含
      空格/换行/非 ASCII/引号，绝不可用 splitlines/split('\\t') 拆分。
    - 非 -z（兼容既有调用与单测注入的假输出）：制表符分隔逐行，形如
      "D\\tpath"、"R100\\told\\tnew"。
    """
    entries: list[tuple[str, str, str]] = []
    if "\x00" in out:
        tokens = [t for t in out.split("\x00") if t]
        i = 0
        while i < len(tokens):
            status = tokens[i][0]
            i += 1
            if status in ("R", "C") and i + 1 < len(tokens):
                old, new = tokens[i], tokens[i + 1]
                i += 2
            elif i < len(tokens):
                old = new = tokens[i]
                i += 1
            else:
                break
            entries.append((status, old, new))
        return entries
    for line in out.splitlines():
        if not line.strip():
            continue
        parts = line.split("\t")
        status = parts[0][0]
        old = parts[1] if len(parts) > 1 else ""
        new = parts[2] if len(parts) > 2 else old
        if not old:
            continue
        entries.append((status, old, new))
    return entries


def strictest_tier(paths: list[str]) -> int | None:
    """多条路径取更严（更低）的 Tier；None = 未归类，最宽松。"""
    known = [t for t in (classify_path(p) for p in paths) if t is not None]
    return min(known) if known else None


def get_changed_files(staged: bool, base: str | None) -> list[tuple[str, str, str]]:
    # -M 让 git 输出 R/C（旧路径 + 新路径），-z 保证非 ASCII/特殊路径不失真；
    # 末尾 `--` 分隔修订与路径限定，避免 base/参数被拼成 pathspec 造成注入。
    if staged:
        out = run_git(["diff", "--cached", "--name-status", "-M", "-z", "--"])
    elif base:
        out = run_git(["diff", "--name-status", "-M", "-z", f"{base}...HEAD", "--"])
    else:
        out = run_git(["diff", "--name-status", "-M", "-z", "HEAD", "--"])
    return parse_name_status(out)


def read_file_lines(path: str, staged: bool) -> list[str]:
    if staged:
        res = subprocess.run(["git", "show", f":{path}"], capture_output=True, text=True, check=False)
        if res.returncode == 0:
            return res.stdout.splitlines()
    p = Path(path)
    if p.exists():
        return p.read_text(encoding="utf-8", errors="replace").splitlines()
    return []


def read_base_line_count(path: str, base_ref: str) -> int | None:
    res = subprocess.run(["git", "show", f"{base_ref}:{path}"], capture_output=True, text=True, check=False)
    if res.returncode != 0:
        return None
    return len(res.stdout.splitlines())


def check_sanitization(path: str, lines: list[str]) -> list[str]:
    errors: list[str] = []
    for idx, line in enumerate(lines, start=1):
        for ip in IPV4_RE.findall(line):
            if ip not in SAFE_IPS and not ip.startswith("192.0.2."):
                errors.append(f"{path}:{idx}: 硬编码 IPv4 字面量 '{ip}' 触发脱敏门")
        if SECRET_RE.search(line):
            errors.append(f"{path}:{idx}: 疑似 secret/token 字面量")
    return errors


def commit_messages_in_range(base: str | None) -> str:
    """返回区间提交信息（Tier-0 例外理由的留痕校验用）。

    --base（CI/push 场景）：取 base..HEAD 的全部提交信息；区间不可得（force push、
    浅克隆）时退回最新一条——校验从宽但绝不静默跳过。--staged（pre-commit 场景）
    提交信息还不存在，返回空串：校验做不了，但要提示提交人自己把理由记进去。
    """
    if not base:
        return ""
    try:
        return run_git(["log", "--pretty=%B", f"{base}..HEAD"])
    except Exception:
        return run_git(["log", "-1", "--pretty=%B"])


# 惯例尾缀只允许剥离最后一处（历史行可能重复拼接两次），正文含「提交信息」字样时不误剥。
# 登记列与提交理由行两侧同等规范化，避免「提交理由含尾缀、登记列只写一次」死锁。
_TAIL_RE = re.compile(
    r"——此串原样出现在(?:(?!——此串原样出现在)[^\n|])*?"
    r"提交信息「Tier-0 例外理由：」行"
    r"(?:，即 `--allow-tier0` 匹配串)?\s*$"
)


def strip_convention_tail(reason: str) -> str:
    """剥离理由末尾所有 A-16 登记惯例尾缀（登记列与提交理由行同口径）。

    历史 append-only 校正行可能重复拼接两遍尾缀，循环剥离至稳定点，
    使单次/两次尾缀与无尾缀形态统一归一为同一精确理由串。
    """
    cur = reason.strip()
    while True:
        nxt = _TAIL_RE.sub("", cur).strip()
        if nxt == cur:
            return cur
        cur = nxt


def tier0_reason_lines_in_range(base: str | None) -> list[str]:
    """抽取区间每个提交里的「Tier-0 例外理由：」规范化理由（A-16 留痕逐条校验用）。

    --base 取 base..HEAD；区间不可得时退回最新一条（与 commit_messages_in_range 同口径，
    从宽但绝不静默跳过）。--staged 没有提交信息，返回空列表。
    """
    if not base:
        return []
    marker = "Tier-0 例外理由："
    try:
        raw = run_git(["log", "--pretty=%B", f"{base}..HEAD"])
    except Exception:
        raw = run_git(["log", "-1", "--pretty=%B"])
    return [strip_convention_tail(line.strip()[len(marker):]) for line in raw.splitlines()
            if line.strip().startswith(marker)]


def registered_tier0_reasons() -> set[str]:
    """A-16 append-only 例外登记表中逐条登记的精确理由集合（fail-closed）。

    只解析表格第 4 列（理由列），与提交理由行同等剥离登记惯例尾缀后整串相等比较；
    不做全文子串匹配，避免理由前缀被当作已登记放行。缺失/不可读时返回空集合。
    """
    reasons: set[str] = set()
    try:
        with open("docs/SECURITY-HARDENING.md", encoding="utf-8") as f:
            for line in f:
                if not line.startswith("|"):
                    continue
                cols = [c.strip() for c in line.strip().strip("|").split("|")]
                if len(cols) < 5:
                    continue
                reason = strip_convention_tail(cols[3])
                if len(reason) > 10:
                    reasons.add(reason)
    except OSError:
        return set()
    return reasons


def main() -> int:
    parser = argparse.ArgumentParser(description="reArtex RSI 修改标准门禁（观察模式默认）。")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--staged", action="store_true", help="检查暂存区（pre-commit 场景）")
    mode.add_argument("--base", type=str, help="基线 ref（CI 区间场景，如 origin/main 或 event.before）")
    parser.add_argument("--tier", type=int, choices=[0, 1, 2], default=1,
                        help="允许的 RSI 层级上限（默认 1 保持兼容，不改动既有调用；"
                             "CI/precommit 强制面统一传 2 = 仅锁 Tier-0；0=最严档）")
    parser.add_argument("--enforce", action="store_true", help="强制模式：命中即非零退出（默认观察模式恒 0）")
    parser.add_argument("--require-evo-id", action="store_true", help="要求 HEAD commit 带 [EVO-YYYYMMDD-NNN]")
    parser.add_argument("--allow-tier0", type=str, metavar="REASON", default=None,
                        help="Tier-0 例外理由（仅 --enforce 下可用，必须非空；--base 模式会校验理由已记入区间提交信息）")
    args = parser.parse_args()

    if args.allow_tier0 is not None:
        if not args.enforce:
            parser.error("--allow-tier0 仅在 --enforce 强制模式下有意义（观察模式本就不阻断）")
        if not args.allow_tier0.strip():
            parser.error("--allow-tier0 的理由不能为空（人工改 Tier-0 必须留痕）")

    base_ref = args.base if args.base else "HEAD"
    changed = get_changed_files(staged=args.staged, base=args.base)
    if not changed:
        print("rsi_guard[观察]: 无变更可查。")
        return 0

    violations: list[str] = []
    tier0_touched = 0
    tier0_exceptions: list[str] = []

    for status, old, new in changed:
        # D：按旧路径判定（git rm guard/guard.go 等同触碰 Tier-0）；
        # R/C：旧路径与新路径同时判级取更严者（git mv 移出/移入 Tier-0 均拦）；
        # 其余：按结果路径判定。
        if status == "D":
            paths = [old]
            desc = f"'{old}'（删除）"
        elif status in ("R", "C"):
            op = "重命名" if status == "R" else "复制"
            paths = [old, new]
            desc = f"{op} '{old}' → '{new}'"
        else:
            paths = [new]
            desc = f"'{new}'"

        tier = strictest_tier(paths)
        tier0_paths = [p for p in dict.fromkeys(paths) if classify_path(p) == 0]
        if tier0_paths:
            tier0_touched += len(tier0_paths)
            detail = "、".join(f"'{p}'" for p in tier0_paths)
            if status in ("R", "C"):
                reason_text = f"{desc}（{detail} 属不可变核心，{op} Tier-0 文件等同触碰）"
            else:
                reason_text = f"{desc} 属不可变核心，不得改写或删除"
            if args.allow_tier0 is not None:
                # 例外放行（仅人工显式 --allow-tier0）：不判失败，但逐条列明，
                # 提交人须按 docs/SECURITY-HARDENING.md「Tier-0 例外登记」留痕。
                tier0_exceptions.append(f"{reason_text}；理由：{args.allow_tier0.strip()}")
            else:
                violations.append(f"[Tier 0 硬锁] {reason_text}；确需修改走例外流程："
                                  "--allow-tier0 <理由> + 理由记入提交信息 + "
                                  "docs/SECURITY-HARDENING.md 例外登记（A-16）。")
        elif tier == 2 and args.tier < 2:
            violations.append(f"[Tier 2 越层] {desc} 需 --tier 2（宏观演化，人工合并 PR）。")
        elif tier == 1 and args.tier < 1:
            violations.append(f"[Tier 1 越层] {desc} 属例行动微演化面，--tier 0 最严档下同样禁止改写。")

        # 删除已无文件内容可查；其余按结果路径（R/C 为新路径）核查膨胀帽与脱敏门。
        if status == "D":
            continue
        check_path = new
        is_skill = check_path.startswith("skills/") and check_path.endswith("/SKILL.md")
        is_prompt = check_path.startswith("agent/prompts/") and check_path.endswith(".md")

        if is_skill or is_prompt:
            lines = read_file_lines(check_path, staged=args.staged)
            if is_skill and len(lines) > SKILL_MAX_LINES:
                violations.append(f"[膨胀帽] '{check_path}' 共 {len(lines)} 行（上限 {SKILL_MAX_LINES}）。")
            if is_prompt:
                old_count = read_base_line_count(check_path, base_ref)
                if old_count and old_count > 0:
                    max_allowed = old_count + math.ceil(old_count * PROMPT_MAX_GROWTH_RATIO)
                    if len(lines) > max_allowed:
                        violations.append(
                            f"[膨胀帽] '{check_path}' 由 {old_count} 行增至 {len(lines)} 行（上限 +15% = {max_allowed}）。"
                        )
            violations.extend(check_sanitization(check_path, lines))

    # Tier-0 例外留痕校验（--base 即 CI/push 场景）：单次全区间子串匹配曾让一个理由串
    # 放行 base..HEAD 全部 Tier-0 触碰（假通过）。现逐条校验区间内每一条
    #「Tier-0 例外理由：」行：必须逐字登记在 docs/SECURITY-HARDENING.md，且
    # --allow-tier0 必须是这些理由之一（不能是提交信息里无关的通用行）。
    # 历史早于 A-16 理由行约定的触碰由对应版本/哈希登记行覆盖，不做倒查误伤。
    if tier0_exceptions and args.base:
        messages = commit_messages_in_range(args.base)
        reason_lines = tier0_reason_lines_in_range(args.base)
        registry = registered_tier0_reasons()
        allow_reason = strip_convention_tail(args.allow_tier0.strip())
        if args.allow_tier0.strip() not in messages:
            violations.append(
                "[Tier-0 例外留痕缺失] --allow-tier0 的理由未出现在区间提交信息中——"
                "把同一段理由写进本次提交的 message（git commit -m）后再推。"
            )
        elif allow_reason not in reason_lines:
            violations.append(
                "[Tier-0 例外留痕缺失] --allow-tier0 的理由不是区间任何提交的"
                "「Tier-0 例外理由：」行——禁止用无关通用串充当例外理由。"
            )
        for reason in reason_lines:
            if reason not in registry:
                violations.append(
                    f"[Tier-0 例外登记缺失] 区间提交的理由未逐字登记在 "
                    f"docs/SECURITY-HARDENING.md：{reason[:160]}"
                )

    if args.require_evo_id:
        commit_msg = run_git(["log", "-1", "--pretty=%B"])
        if not EVO_ID_RE.search(commit_msg):
            violations.append("[溯源] 最新 commit message 缺 [EVO-YYYYMMDD-NNN] 引用。")

    mode_label = "强制" if args.enforce else "观察"
    for exc in tier0_exceptions:
        print(f"rsi_guard[{mode_label}][Tier-0 例外] {exc}", file=sys.stderr if args.enforce else sys.stdout)
    if violations:
        stream = sys.stderr if args.enforce else sys.stdout
        print(f"rsi_guard[{mode_label}] 命中 {len(violations)} 条（Tier0 触碰 {tier0_touched} 个文件）：", file=stream)
        for v in violations:
            print(f"  - {v}", file=stream)
        if args.enforce:
            return 1
        print(
            "rsi_guard[观察]: 以上为基线记录，未阻断（强制模式需 --enforce）。",
            file=sys.stdout,
        )
        return 0

    if tier0_exceptions and args.enforce:
        note = ("理由已校验留痕" if args.base else "留痕将在 CI --base 校验")
        print(
            f"rsi_guard[强制] 通过（Tier-0 例外 {len(tier0_exceptions)} 条，{note}；"
            "请确认 docs/SECURITY-HARDENING.md 例外登记已更新）。"
        )
        return 0

    print(f"rsi_guard[{mode_label}] 通过（{len(changed)} 个文件按 Tier {args.tier} 规则核查）。")
    return 0


if __name__ == "__main__":
    sys.exit(main())
