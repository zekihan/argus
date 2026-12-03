const refreshInterval = 60_000;
const retryInterval = 10_000;
const requestTimeout = 10_000;
const staleAfter = 2 * refreshInterval;

const refreshStatus = document.getElementById("live-refresh-status");
const refreshLink = document.getElementById("refresh-details");
const unhealthyLink = document.getElementById("unhealthy-shortcut");
const liveAnnouncement = document.getElementById("live-announcement");
const detailsBar = document.getElementById("details-bar");
const detailsLabel = document.getElementById("detail-snapshot-label");
const sectionSelector = "[data-detail-section]";
const rowSelector = ".check-row, .suppressions li[id]";
const detailSections = Array.from(document.querySelectorAll(sectionSelector));
const defaultRefreshURL = refreshLink.href;
const summary = document.getElementById("live-health");
const heading = summary.querySelector("h2");
const timeLabel = summary.querySelector(".snapshot-label");
const time = summary.querySelector("time");
const openPrefix = summary.querySelector(".open-count-label");
const openCount = summary.querySelector(".open-count");
const scoreboard = summary.querySelector(".scoreboard");
const counters = {
  healthy: scoreboard.querySelector(".ink-healthy"),
  unhealthy: scoreboard.querySelector(".ink-unhealthy"),
  pending: scoreboard.querySelector(".ink-pending"),
};
const tones = ["healthy", "unhealthy", "pending", "unknown"];
const detailsTime = Date.parse(time.dateTime);
const detailHeadline = heading.textContent;
const detailOpenCount = openCount.textContent;
const detailCounts = Object.fromEntries(Object.entries(counters).map(([verdict, element]) => [verdict, element.textContent]));

let lastUpdate = Date.now();
let lastReading = detailsTime;
let staleTimer;
let refreshTimer;
let refreshing = false;
let olderDetails = false;

function showRefreshStatus(message, live, announce) {
  if (refreshStatus.textContent !== message) {
    refreshStatus.textContent = message;
    if (announce) liveAnnouncement.textContent = message;
  }
  refreshStatus.classList.toggle("live", live);
  refreshStatus.classList.toggle("delayed", !live);
}

function showDetailsAge(label, warn) {
  if (detailsLabel.textContent !== label) detailsLabel.textContent = label;
  detailsLabel.classList.toggle("delayed", warn);
}

function setRefreshDestination() {
  const bar = detailsBar.getBoundingClientRect();
  let target = document.querySelector(":target");
  const rect = target?.getBoundingClientRect();
  if (!target?.matches(`${sectionSelector}, ${rowSelector}`) ||
      rect.bottom <= bar.bottom || rect.top >= innerHeight) {
    target = null;
  }
  if (!target && bar.top <= 1) {
    target = detailSections.find(section => section.getBoundingClientRect().bottom > bar.bottom);
  }

  const url = new URL(defaultRefreshURL);
  if (target) {
    url.hash = target.id;
    url.searchParams.delete("focus");
    if (target.matches(rowSelector)) url.searchParams.set("focus", target.id);
  }
  refreshLink.href = url.href;
}

function markSummaryStale() {
  if (summary.classList.contains("stale")) return;

  summary.classList.add("stale");
  heading.textContent = "Current status unknown";
  timeLabel.textContent = "Last updated";
  openPrefix.textContent = "Last reported ";
  scoreboard.setAttribute("aria-label", "Last reported monitored items by verdict");
  showDetailsAge("Last known details", true);
  showRefreshStatus("Live summary is stale. Retrying", false, true);
}

function scheduleStaleStatus() {
  clearTimeout(staleTimer);
  staleTimer = setTimeout(markSummaryStale, staleAfter);
}

function updateSummary(next) {
  const previous = heading.textContent;
  const restored = refreshStatus.classList.contains("delayed");
  const open = `${next.open}${next.openTruncated ? "+" : ""} open ${next.open === 1 && !next.openTruncated ? "incident" : "incidents"}`;
  let countsChanged = openCount.textContent !== open;
  let detailsDiffer = detailHeadline !== next.headline || detailOpenCount !== open;
  for (const [verdict, element] of Object.entries(counters)) {
    const value = String(next[verdict]);
    if (detailCounts[verdict] !== value) detailsDiffer = true;
    if (element.textContent !== value) {
      countsChanged = true;
      element.textContent = value;
    }
  }
  heading.textContent = next.headline;
  time.dateTime = next.asOf;
  time.textContent = next.updated;
  timeLabel.textContent = "Updated";
  openPrefix.textContent = "";
  openCount.textContent = open;
  scoreboard.setAttribute("aria-label", "Monitored items by verdict");
  summary.classList.remove("stale", ...tones);
  summary.classList.add(next.tone);
  unhealthyLink.hidden = next.unhealthy === 0 && document.activeElement !== unhealthyLink;
  lastUpdate = Date.now();
  lastReading = Date.parse(next.asOf);
  scheduleStaleStatus();

  olderDetails ||= detailsDiffer || lastReading > detailsTime;
  const detailStatus = olderDetails ? "Older details" : "Details as of";
  showDetailsAge(detailsDiffer ? "Details differ from live" : detailStatus, detailsDiffer);
  showRefreshStatus("Updates every 60 seconds", true, false);
  if (next.headline !== previous) {
    liveAnnouncement.textContent = next.headline;
  } else if (countsChanged) {
    liveAnnouncement.textContent = `${next.healthy} healthy, ${next.unhealthy} unhealthy, ${next.pending} pending, ${open}.`;
  } else if (restored) {
    liveAnnouncement.textContent = "Live updates resumed";
  }
}

function validateSummary(value) {
  const asOf = typeof value?.asOf === "string" ? Date.parse(value.asOf) : NaN;
  if (!Number.isFinite(asOf) || asOf < lastReading ||
      typeof value.updated !== "string" || !value.updated.trim() ||
      typeof value.headline !== "string" || !value.headline.trim() ||
      !tones.includes(value.tone) || typeof value.openTruncated !== "boolean" ||
      [value.healthy, value.unhealthy, value.pending, value.open].some(
        count => !Number.isSafeInteger(count) || count < 0,
      )) {
    throw new Error("Live summary incomplete");
  }
  return value;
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
    if (!response.ok || response.headers.get("Content-Type")?.split(";")[0] !== "application/json") {
      throw new Error("Live summary unavailable");
    }

    updateSummary(validateSummary(await response.json()));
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

new ResizeObserver(() => {
  document.documentElement.style.setProperty("--details-bar-height", `${detailsBar.offsetHeight}px`);
}).observe(detailsBar);
for (const event of ["focus", "pointerdown", "click"]) {
  refreshLink.addEventListener(event, setRefreshDestination);
}
window.addEventListener("hashchange", setRefreshDestination);
unhealthyLink.addEventListener("blur", () => {
  unhealthyLink.hidden = Number(counters.unhealthy.textContent) === 0;
});

showRefreshStatus("Updates every 60 seconds", true, false);
scheduleStaleStatus();
refreshTimer = setTimeout(refreshSummary, refreshInterval);
