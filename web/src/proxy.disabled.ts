// Proxy disabled（P2 前端审计）。
// 文件名以 `.disabled` 结尾，Next.js 不会把它加载为 proxy/middleware；
// 生产静态导出（next.config.mjs: output="export"）也没有任何 Next 服务端运行时。
// 因此本文件是死代码：既无导入/调用点，也不参与鉴权或路由跳转。
// 鉴权边界在 Go 后端 `requireAuth`（server/auth.go）的 JWT 校验；
// 前端 token 同步 cookie 仅供同源 SSE 携带（见 web/src/lib/auth.ts 注释），
// 不存在 middleware 读取前提，不要把 cookie 当作服务端身份来源。
// 仅当脱离静态导出、决定显式启用 Next proxy 时才改名为 `proxy.ts` 并重写逻辑。
import { type NextRequest, NextResponse } from "next/server";

/**
 * Runs before requests complete.
 * Use for rewrites, redirects, or header changes.
 * Refer to Next.js Proxy docs for more examples.
 */
export function proxy(_req: NextRequest) {
  // Example: redirect to dashboard if user is logged in
  // const token = req.cookies.get("session_token")?.value;
  // if (token && req.nextUrl.pathname === "/auth/login")
  //   return NextResponse.redirect(new URL("/dashboard", req.url));

  return NextResponse.next();
}

/**
 * Matcher runs for all routes.
 * To skip assets or APIs, use a negative matcher from docs.
 */
export const config = {
  matcher: "/:path*",
};
