# syntax=docker/dockerfile:1
#
# 运行镜像（不在镜像里编译）：只装常用工具，放入**预编译好的 Linux 单二进制**。
# 二进制由 CI 的 binaries job 交叉编译（纯 Go、无 QEMU），按目标架构放在
# 构建上下文的 dist/artex-linux-<TARGETARCH>/artex。这样多架构构建时 arm64 只需
# 模拟 apt 层，不再模拟 Next/Go 编译，速度快得多。
#
# 本地构建镜像用仓库根目录的 ./build-image.sh：它会编出二进制、放到 Dockerfile
# 消费的位置（dist/artex-linux-<arch>/artex），并把版本号作为
# ARTEX_BINARY_VERSION 传给构建期校验，避免把上一次留下的旧二进制装进镜像。
#
# 手工构建则必须自己保证三件事都成立：
#   1) dist/artex-linux-<arch>/artex 是刚编出来的那个二进制（不是上一次留下的）
#   2) 二进制的版本号与 --build-arg ARTEX_BINARY_VERSION 一致
#   3) 该版本号由 -ldflags "-X main.version=<版本>" 注入（否则版本是 "dev"，
#      校验只能对到 "dev"，起不到区分新旧的作用）
# 基础镜像按多架构 OCI index digest 钉死：2026-12-27 经 registry-1.docker.io 实时
# 核验（python:3.12-slim-bookworm → 此 digest，含 linux/amd64 与 linux/arm64 两个
# 清单，TARGETARCH 仍由 BuildKit 正常解析）。更新基础镜像必须重新核验 digest，
# 不得凭猜测写摘要；若无法联网核验则保留本 digest 不动。
FROM python:3.12-slim-bookworm@sha256:632b142d1919e68b62ff253ce73cec78dc0ea7ae7809f096f50e36311ac3d0b2
ARG TARGETARCH
# Playwright 浏览器下载源（可选）：官方 CDN（cdn.playwright.dev）不可达的环境，
# 构建时传 --build-arg PLAYWRIGHT_DOWNLOAD_HOST=https://cdn.npmmirror.com/binaries/playwright
# 走镜像站；默认空 = 官方源（CI/海外环境零改动）。
ARG PLAYWRIGHT_DOWNLOAD_HOST=""
ENV PLAYWRIGHT_DOWNLOAD_HOST=${PLAYWRIGHT_DOWNLOAD_HOST}
# 常用工具：ripgrep / curl / vim，加一批 recon 常备件（按需增删）。
# poppler-utils：F-09 附件 PDF→页图转换的后端（pdftoppm），不装则附件转换
# 在镜像里永远 fail-visible（「pdftoppm 未安装」）——功能缺口非可选优化。
# Node 从 NodeSource 装 20.x：bookworm 自带的 apt nodejs 是 18，Playwright 要求 >=20。
# 不再 `curl ... | bash -`：先落地到临时文件并校验 SHA-256 再执行，杜绝远端内容被
# 篡改后以 root 直接执行。摘要为 2026-12-27 实测 setup_20.x 的 sha256；
# NodeSource 更新脚本时必须先重新下载核对并同步改本 ARG，校验失败即构建失败。
ARG NODESOURCE_SETUP_SHA256=2c4c6683a17b6f4128898a7b521e3c8bb725a99ffaf1b5e32ac97c6fa7d381be
RUN set -eu; \
    apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates ripgrep curl wget vim git jq unzip poppler-utils \
      dnsutils iputils-ping netcat-openbsd inetutils-telnet whois nmap; \
    ns_setup="$(mktemp)"; \
    trap 'rm -f "$ns_setup"' EXIT; \
    curl -fsSL https://deb.nodesource.com/setup_20.x -o "$ns_setup"; \
    echo "${NODESOURCE_SETUP_SHA256}  ${ns_setup}" | sha256sum -c -; \
    bash "$ns_setup"; \
    apt-get install -y --no-install-recommends nodejs; \
    rm -rf /var/lib/apt/lists/*
# 预装 Playwright MCP 与 CLI（全局），运行时不再 npx 联网下载。
# @playwright/mcp：browser MCP 直接 `npx @playwright/mcp`（已全局装好，无需 -y/@latest）。
# @playwright/cli：提供 playwright-cli，装完顺带 --help 验证可执行。
# 再装 playwright（提供浏览器管理），装完用 --with-deps 预置 chromium 及其系统依赖，
# 这样容器内 MCP/CLI 首次启动即可用，不再联网下载浏览器。
# 三件套均钉到确切版本，禁止 @latest（构建可复现 + 避免上游供应链变动）：
# web/package-lock.json 仅含 @playwright/test ^1.51.1 的 peer 范围、无三件套锁版本，
# 故版本来源为 2026-12-27 npm registry 元数据实查：@playwright/mcp@0.0.88 与
# @playwright/cli@0.1.27 均依赖 playwright 1.67.0-alpha-2026-12-17；
# playwright 也钉同一版本，确保 playwright install --with-deps chromium 装出的浏览器
# 修订号与 MCP/CLI 内部依赖完全一致。升级时三者一起核验并同步 bump。
ARG PLAYWRIGHT_MCP_VERSION=0.0.88
ARG PLAYWRIGHT_CLI_VERSION=0.1.27
ARG PLAYWRIGHT_VERSION=1.67.0-alpha-2026-12-17
RUN npm install -g \
      "@playwright/mcp@${PLAYWRIGHT_MCP_VERSION}" \
      "@playwright/cli@${PLAYWRIGHT_CLI_VERSION}" \
      "playwright@${PLAYWRIGHT_VERSION}" \
    && playwright-cli --help \
    && playwright install --with-deps chromium \
    && rm -rf /var/lib/apt/lists/*
WORKDIR /app
# 预编译好的对应架构二进制。
#
# 路径与 build.sh 的产物布局一致（dist/artex-<os>-<arch>/artex）：布局只有这一处，
# 本地跑 build.sh 就能直接喂给 docker build，CI 侧则由 release.yml 把同一份产物
# 下载到同样的位置。以前两边各用一套路径（本地 dist/<arch>/、CI 靠 artifact 下载
# 铺出来），忘了同步就会让 docker build 拿到上一次的旧文件。
#
# ARTEX_BINARY_VERSION 是这次构建期望的版本号，必填：构建期会跑一次装进去的
# 二进制，核对它自报的版本。少了这个校验，路径下若是上一次构建留下的旧文件，
# 镜像照样构建成功 —— 层哈希变了、镜像 ID 变了，看着像刚编的，旧二进制就这么
# 被静默装了进去。
ARG ARTEX_BINARY_VERSION=""
COPY dist/artex-linux-${TARGETARCH}/artex /app/artex
# SARIF driver 版本从 VERSION 读取（report/findings_txt_sarif_html.go），
# 缺此文件容器导出会回退旧版本号 0.15.36。
COPY VERSION /app/VERSION
# 守护启动脚本：进程退出后按退出码决定是否重新拉起，页面一键更新靠它完成换装。
# 它同时负责把 SIGTERM 转发给 artex —— docker stop 只把信号发给 PID 1，
# 不转发的话 artex 收不到、做不了优雅关闭，10 秒后被 SIGKILL 硬杀。
COPY start.sh /app/start.sh
COPY verify-binary-version.sh /usr/local/bin/verify-binary-version.sh
# 交付前的两条安全验收：环境块洁净性、ptrace 封闭。release workflow 的冒烟
# job 会跑它们 —— 一次性的结论不算数，要有门守着。
COPY verify-secret-env.sh /usr/local/bin/verify-secret-env.sh
COPY verify-ptrace-blocked.sh /usr/local/bin/verify-ptrace-blocked.sh
RUN chmod +x /app/artex /app/start.sh /usr/local/bin/verify-binary-version.sh \
    /usr/local/bin/verify-secret-env.sh /usr/local/bin/verify-ptrace-blocked.sh
RUN /usr/local/bin/verify-binary-version.sh /app/artex "$ARTEX_BINARY_VERSION"
COPY skills/ /app/skills/
# 交付前的第三道验收：镜像里的 skills/ 必须**恰好**是三个公开 skill。
#
# 为什么要有这道门：上一行是 `COPY skills/ /app/skills/` —— 构建上下文里有什么
# 就装什么。本机的私有 recon skill（名称属本机私有信息，清单在本地
# secrets/scan-*.local，不进版本库）一旦留在工作树里，就会被装进公开镜像：
# 目录名本身就暴露个人工具链。.dockerignore 已经用白名单挡住了它们，这里再加
# 一道 —— 挡住「白名单被改松」与「构建上下文来源不对」这两种情况。
#
# 白名单改了必须同步改这里：新加公开 skill 时两处一起改，否则构建直接失败。
RUN set -eu; \
    for d in /app/skills/*; do \
      case "$(basename "$d")" in \
        api-recon|playwright-cli|scopesentry) ;; \
        *) echo "镜像里出现未登记的 skill: $(basename "$d")" >&2; exit 1 ;; \
      esac; \
    done; \
    for d in api-recon playwright-cli scopesentry; do \
      test -d "/app/skills/$d" || { echo "镜像里缺少公开 skill: $d" >&2; exit 1; }; \
    done
# 运行身份：当前保留 root，不新增 USER 指令——镜像内 nmap 的 SYN 扫描等原始报文
# 探测需要 CAP_NET_RAW，/app/data（SQLite + jwt.key）与 start.sh 换装也需要对挂载目录
# 的写权限；直接切非 root 会静默破坏 nmap 扫描与持久化语义（且 compose 现役配置以
# 默认能力集运行，未单独授予非 root 该能力）。
# 去 root 的可落地方案：新增专用非 root 用户并对 /app/data 做 chown，同时在容器运行
# 时按最小权限补 `cap_add: [NET_RAW]`（或给 nmap 二进制设 file capability），并验证
# playwright/chromium 与 start.sh 的非 root 行为后再加 `USER`。在本项落地前不要盲加 USER。
# data/（SQLite + jwt.key）持久化点
VOLUME ["/app/data"]
EXPOSE 8787 8788
ENTRYPOINT ["/app/start.sh"]
CMD ["-addr", ":8787", "-proxy", ":8788"]
