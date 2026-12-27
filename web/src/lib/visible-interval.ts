/**
 * 仅在页面可见时运行的定时器：document.hidden 时停表，切回可见立即补跑一次并恢复周期。
 * 返回清理函数（调用后停止定时并解绑 visibilitychange），用法与 useEffect 的 cleanup 一致。
 */
export function visibleSetInterval(fn: () => unknown, ms: number): () => void {
  if (typeof document === "undefined")
    return () => {
      /* SSR: no document */
    };

  let timer: ReturnType<typeof setInterval> | null = null;
  let paused = document.hidden;
  let disposed = false;
  const start = () => {
    if (disposed || paused || timer !== null) return;
    timer = setInterval(() => {
      if (document.hidden) return;
      fn();
    }, ms);
  };
  const stop = () => {
    if (timer === null) return;
    clearInterval(timer);
    timer = null;
  };
  const onVisibility = () => {
    if (disposed) return;
    if (document.hidden) {
      paused = true;
      stop();
      return;
    }
    if (!paused) return;
    paused = false;
    fn();
    start();
  };

  start();
  document.addEventListener("visibilitychange", onVisibility);

  return () => {
    disposed = true;
    stop();
    document.removeEventListener("visibilitychange", onVisibility);
  };
}
