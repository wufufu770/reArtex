// P2-8：JWT 仅由后端以 HttpOnly + Secure + SameSite=Strict cookie 下发与保存；
// 浏览器侧 localStorage 只保留无凭据的会话标记（供路由守卫与 SSE 展示判定），
// 任何脚本/XSS 都拿不到 token 本体。
const SESSION_MARKER = "artex_session";

export interface CurrentUser {
  id: string;
  name: string;
  username: string;
  email: string;
  avatar: string;
  role: string;
}

export const auth = {
  getToken(): string | null {
    if (typeof window === "undefined") return null;
    // 非凭据会话标记（"session"），绝不作为 Authorization Bearer 发送。
    return localStorage.getItem(SESSION_MARKER) ?? (process.env.NEXT_PUBLIC_MOCK === "1" ? "mock-demo" : null);
  },

  setToken(_jwt: string): void {
    // 后端 authLogin/authInit 已下发 HttpOnly cookie；此处仅置非凭据标记。
    localStorage.setItem(SESSION_MARKER, "session");
  },

  clearToken(): void {
    localStorage.removeItem(SESSION_MARKER);
    // 同步清服务端 HttpOnly cookie（fire-and-forget）。
    if (typeof window !== "undefined") {
      void fetch("/api/auth/logout", { method: "POST", credentials: "same-origin" }).catch(() => {});
    }
  },

  // 单操作者模型：用户名由服务端 JWT subject 派生，前端不再从可解读的 token 里解析。
  getCurrentUser(): CurrentUser | null {
    if (!this.getToken()) return null;
    return { id: "1", name: "ARTEX", username: "ARTEX", email: "", avatar: "", role: "operator" };
  },
};
