#!/usr/bin/env python3
"""scripts/crsi_guard.py — A-16 gen2：CRSI Evolution Guard 门禁入口。

卡 CRSI-21/CRSI-27（Phase-0）命名映射：
  - gen1：scripts/rsi_guard.py —— Tier-1 Skill/prompt 专属白名单的 staged 提交
    门禁（每卡 Tier-2 强制核查的执行者，保留零删改）；
  - gen2：本文件 —— CRSI Evolution Guard 的命名入口。

职责边界（防逻辑重复=单一真相源）：
  - **提交门禁**（staged 提交能进什么）：委托 scripts/rsi_guard.py（argv 透传），
    白名单/分级规则只在那一份里；
  - **候选门禁**（CRSI 候选不能改什么）：宿主侧在 Go 内实施
    internal/evolutionguard.ValidateCandidate（Tier-0/TrustRoot/Controller/delete
    门/scope·egress/audit 六类冻结清单+diff·manifest 双重校验+删除走
    DeleteApproval），本脚本不复制其判定——「全部被宿主侧拒绝；模型 prompt 改写
    无法绕过」的验收证据在 internal/evolutionguard/attackmatrix_test.go。

本脚本自身在保护器自锁清单内（internal/evolutionguard/selflock.go
protectorScriptPaths）：候选不得修改。
"""

import subprocess
import sys

DELEGATE = "scripts/rsi_guard.py"


def main(argv):
    cmd = [sys.executable, DELEGATE] + list(argv)
    print("crsi_guard（gen2 入口）→ 委托 staged 门禁：", DELEGATE, file=sys.stderr)
    return subprocess.call(cmd)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
