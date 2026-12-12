// Lightweight polling helper:
// - Prevents overlapping in-flight requests when the backend is busy
// - Automatically pauses when the browser tab is hidden (document.visibilityState === "hidden")
// - Immediately refreshes once when the user switches back to the tab

export function startSmartPoll(
  fn: () => Promise<void> | void,
  intervalMs: number,
  options?: { immediate?: boolean },
): () => void {
  let stopped = false;
  let inFlight = false;
  let timer: ReturnType<typeof setInterval> | null = null;

  const run = () => {
    if (stopped || inFlight) return;
    if (typeof document !== "undefined" && document.visibilityState === "hidden") return;
    inFlight = true;
    Promise.resolve()
      .then(() => fn())
      .catch(() => {
        // Callers handle their own errors; swallow here to keep poll loop alive.
      })
      .finally(() => {
        inFlight = false;
      });
  };

  const onVisibility = () => {
    if (!stopped && typeof document !== "undefined" && document.visibilityState === "visible") {
      run();
    }
  };

  if (options?.immediate !== false) {
    run();
  }
  timer = setInterval(run, intervalMs);
  if (typeof document !== "undefined") {
    document.addEventListener("visibilitychange", onVisibility);
  }

  return () => {
    stopped = true;
    if (timer !== null) {
      clearInterval(timer);
      timer = null;
    }
    if (typeof document !== "undefined") {
      document.removeEventListener("visibilitychange", onVisibility);
    }
  };
}
