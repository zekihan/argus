const refreshInterval = 60_000;
const retryInterval = 10_000;
const requestTimeout = 10_000;
const refreshStatus = document.getElementById("live-refresh-status");

function showRefreshStatus(retrying) {
  const message = retrying ? "Update delayed. Retrying" : "Updates every 60 seconds";
  if (refreshStatus.textContent !== message) refreshStatus.textContent = message;
  refreshStatus.classList.toggle("live", !retrying);
}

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
    if (!summary) {
      throw new Error("Live summary missing");
    }
    document.getElementById("live-health").replaceWith(summary);
    showRefreshStatus(false);
  } catch {
    showRefreshStatus(true);
    delay = retryInterval;
  } finally {
    clearTimeout(timeout);
    setTimeout(refreshSummary, delay);
  }
}

showRefreshStatus(false);
setTimeout(refreshSummary, refreshInterval);
