const refreshInterval = 60_000;
const retryInterval = 10_000;
const requestTimeout = 10_000;
const staleAfter = 2 * refreshInterval;

const refreshStatus = document.getElementById("live-refresh-status");
const refreshLink = document.getElementById("refresh-details");
const liveAnnouncement = document.getElementById("live-announcement");
const detailLabel = document.getElementById("detail-snapshot-label");
const detailCounts = document.getElementById("live-health").dataset.healthCounts;

let lastUpdate = Date.now();
let staleTimer;
let refreshTimer;
let refreshing = false;

function showRefreshStatus(message, live, announce) {
  if (refreshStatus.textContent !== message) {
    refreshStatus.textContent = message;
    if (announce) liveAnnouncement.textContent = message;
  }
  refreshStatus.classList.toggle("live", live);
  refreshStatus.classList.toggle("delayed", !live);
}

function markSummaryStale() {
  const summary = document.getElementById("live-health");
  if (summary.classList.contains("stale")) return;

  summary.classList.add("stale");
  summary.querySelector("h2").textContent = "Current status unknown";
  summary.querySelector(".snapshot-label").textContent = "Last updated";
  summary.querySelector(".open-count-label").textContent = "Last reported ";
  summary.querySelector(".scoreboard").setAttribute("aria-label", "Last reported monitored items by verdict");
  refreshLink.textContent = "Reload dashboard";
  showRefreshStatus("Live summary is stale. Retrying", false, true);
}

function scheduleStaleStatus() {
  clearTimeout(staleTimer);
  staleTimer = setTimeout(markSummaryStale, staleAfter);
}

function replaceSummary(summary) {
  const current = document.getElementById("live-health");
  const previous = current.querySelector("h2").textContent;
  const headline = summary.querySelector("h2").textContent;
  const restored = refreshStatus.classList.contains("delayed");
  current.replaceWith(summary);
  lastUpdate = Date.now();
  scheduleStaleStatus();

  if (summary.dataset.healthCounts !== detailCounts) {
    detailLabel.textContent = "Older details";
    detailLabel.classList.add("delayed");
  }
  refreshLink.textContent = "Refresh details";
  showRefreshStatus("Updates every 60 seconds", true, false);
  if (headline !== previous) {
    liveAnnouncement.textContent = headline;
  } else if (restored) {
    liveAnnouncement.textContent = "Live updates resumed";
  }
}

function parseSummary(html) {
  const parsed = new DOMParser().parseFromString(html, "text/html");
  const summary = parsed.getElementById("live-health");
  if (!summary?.dataset.healthCounts || !summary.querySelector("h2")?.textContent.trim() ||
      !summary.querySelector(".snapshot-label") || !summary.querySelector(".open-count-label")) {
    throw new Error("Live summary incomplete");
  }

  const time = summary.querySelector("time[datetime]");
  const counters = [...summary.querySelectorAll(".scoreboard .score-value")];
  if (!Number.isFinite(Date.parse(time?.dateTime)) || counters.length !== 3 ||
      counters.some(counter => !/^\d+$/.test(counter.textContent.trim())) ||
      summary.querySelectorAll(".scoreboard .score-label").length !== 3) {
    throw new Error("Live summary measurements missing");
  }
  return summary;
}

async function refreshSummary() {
  if (refreshing) return;
  refreshing = true;
  clearTimeout(refreshTimer);
  let delay = refreshInterval;

  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), requestTimeout);
  try {
    const response = await fetch("/?panel=live-health", {
      cache: "no-store",
      signal: controller.signal,
    });
    if (!response.ok) throw new Error("Live summary unavailable");

    replaceSummary(parseSummary(await response.text()));
  } catch {
    if (Date.now() - lastUpdate >= staleAfter) {
      markSummaryStale();
    } else {
      showRefreshStatus("Update delayed. Retrying", false, true);
    }
    delay = retryInterval;
  } finally {
    clearTimeout(timeout);
    refreshing = false;
    refreshTimer = setTimeout(refreshSummary, delay);
  }
}

document.addEventListener("visibilitychange", () => {
  if (document.visibilityState !== "visible") return;
  const age = Date.now() - lastUpdate;
  if (age >= staleAfter) markSummaryStale();
  if (age >= refreshInterval) refreshSummary();
});

showRefreshStatus("Updates every 60 seconds", true, false);
scheduleStaleStatus();
refreshTimer = setTimeout(refreshSummary, refreshInterval);
