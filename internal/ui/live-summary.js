const refreshInterval = 60_000;
const retryInterval = 10_000;
const requestTimeout = 10_000;

async function refreshSummary() {
  let delay = refreshInterval;
  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), requestTimeout);

  try {
    const response = await fetch("/?panel=live-health", {
      cache: "no-store",
      signal: controller.signal,
    });
    if (!response.ok) throw new Error("Live summary unavailable");

    const parsed = new DOMParser().parseFromString(await response.text(), "text/html");
    const summary = parsed.getElementById("live-health");
    if (!summary || !summary.querySelector("#live-retry")) {
      throw new Error("Live summary missing");
    }
    document.getElementById("live-health").replaceWith(summary);
  } catch {
    const retry = document.getElementById("live-retry");
    if (!retry.textContent) retry.textContent = " · Retrying update";
    delay = retryInterval;
  } finally {
    clearTimeout(timeout);
    setTimeout(refreshSummary, delay);
  }
}

setTimeout(refreshSummary, refreshInterval);
