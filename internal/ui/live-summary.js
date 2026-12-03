const refreshInterval = 60_000;
const retryInterval = 10_000;
const requestTimeout = 10_000;
const staleAfter = 2 * refreshInterval;
const sectionSelector = "[data-detail-section]";
const rowSelector = ".check-row, .suppressions li[id]";
const tones = ["healthy", "unhealthy", "pending", "unknown"];
const detailsDifferLabel = "Details differ from live";

async function fetchOverview(destination, signal) {
  const response = await fetch(destination, { cache: "no-store", mode: "same-origin", signal });
  if (!response.ok || response.headers.get("Content-Type")?.split(";")[0] !== "text/html") {
    throw new Error("Details refresh unavailable");
  }
  const url = new URL(response.url);
  const parsed = new DOMParser().parseFromString(await response.text(), "text/html");
  const main = parsed.querySelector("main#main");
  if (url.origin !== destination.origin || url.pathname !== destination.pathname ||
      main?.lastElementChild?.id !== "live-overview-end" || !main.querySelector("#live-health[data-revision]")) {
    throw new Error("Details refresh incomplete");
  }
  for (const script of main.querySelectorAll("script")) script.remove();
  url.hash ||= url.searchParams.get("focus") || destination.hash;
  return { main, url };
}

function focusRefreshedOverview(url) {
  const target = document.getElementById(url.hash.slice(1));
  if (target?.matches(`${sectionSelector}, ${rowSelector}`)) {
    target.classList.add("refresh-target");
    target.focus({ preventScroll: true });
    target.scrollIntoView({ block: "start" });
  } else {
    document.getElementById("refresh-details").focus({ preventScroll: true });
  }
  document.getElementById("live-announcement").textContent = "Details refreshed";
}

function startLiveOverview() {
  const lifetime = new AbortController();
  const { signal } = lifetime;
  const main = document.getElementById("main");
  const refreshStatus = document.getElementById("live-refresh-status");
  const refreshLink = document.getElementById("refresh-details");
  const retryButton = document.getElementById("retry-connection");
  const unhealthyLink = document.getElementById("unhealthy-shortcut");
  const liveAnnouncement = document.getElementById("live-announcement");
  const detailsBar = document.getElementById("details-bar");
  const detailsLabel = document.getElementById("detail-snapshot-label");
  const detailSections = Array.from(main.querySelectorAll(sectionSelector));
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
  const detailsTime = Date.parse(time.dateTime);
  const detailRevision = summary.dataset.revision;

  let lastUpdate = Date.now();
  let lastReading = detailsTime;
  let staleTimer;
  let refreshTimer;
  let pollRequest;
  let refreshingDetails = false;
  let olderDetails = false;

  function showRefreshStatus(message, live, announce) {
    if (refreshStatus.textContent !== message) {
      refreshStatus.textContent = message;
      if (announce) liveAnnouncement.textContent = message;
    }
    refreshStatus.classList.toggle("live", live);
    refreshStatus.classList.toggle("delayed", !live);
    if (refreshLink.hidden === live) {
      const shown = live ? refreshLink : retryButton;
      const hidden = live ? retryButton : refreshLink;
      shown.hidden = false;
      if (document.activeElement === hidden) shown.focus({ preventScroll: true });
      hidden.hidden = true;
    }
  }

  function showDetailsAge(label, warn) {
    if (detailsLabel.textContent !== label) detailsLabel.textContent = label;
    detailsLabel.classList.toggle("delayed", warn);
  }

  function setRefreshDestination() {
    const bar = detailsBar.getBoundingClientRect();
    let target = document.getElementById(location.hash.slice(1));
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
    const detailsDiffer = next.revision !== detailRevision;
    const newDifference = detailsDiffer && detailsLabel.textContent !== detailsDifferLabel;
    for (const [verdict, element] of Object.entries(counters)) {
      const value = String(next[verdict]);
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
    showDetailsAge(detailsDiffer ? detailsDifferLabel : detailStatus, detailsDiffer);
    showRefreshStatus("Updates every 60 seconds", true, false);

    const messages = [];
    if (next.headline !== previous) {
      messages.push(next.headline);
    } else if (countsChanged) {
      messages.push(`${next.healthy} healthy, ${next.unhealthy} unhealthy, ${next.pending} pending, ${open}`);
    }
    if (newDifference) messages.push(`${detailsDifferLabel}. Refresh details to update the snapshot`);
    if (messages.length) {
      liveAnnouncement.textContent = messages.join(". ");
    } else if (restored) {
      liveAnnouncement.textContent = "Live updates resumed";
    }
  }

  function validateSummary(value) {
    const asOf = typeof value?.asOf === "string" ? Date.parse(value.asOf) : NaN;
    if (!Number.isFinite(asOf) || asOf < lastReading ||
        typeof value.revision !== "string" || !/^[a-f0-9]{64}$/.test(value.revision) ||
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

  function scheduleRefresh(delay) {
    clearTimeout(refreshTimer);
    refreshTimer = setTimeout(refreshSummary, delay);
  }

  async function refreshSummary(manual = false) {
    if (pollRequest || signal.aborted) return;
    clearTimeout(refreshTimer);
    let delay = refreshInterval;

    const controller = new AbortController();
    pollRequest = controller;
    const timeout = setTimeout(() => controller.abort(), requestTimeout);
    if (manual) showRefreshStatus("Retrying connection", false, true);
    try {
      const response = await fetch("/?panel=live-health", {
        cache: "no-store",
        signal: controller.signal,
      });
      if (!response.ok || response.headers.get("Content-Type")?.split(";")[0] !== "application/json") {
        throw new Error("Live summary unavailable");
      }
      const next = validateSummary(await response.json());
      if (!signal.aborted) updateSummary(next);
    } catch {
      if (signal.aborted) return;
      if (Date.now() - lastUpdate >= staleAfter) {
        markSummaryStale();
      } else if (!manual) {
        showRefreshStatus("Update delayed. Retrying", false, true);
      }
      if (manual) showRefreshStatus("Connection still unavailable. Retrying", false, true);
      delay = retryInterval;
    } finally {
      clearTimeout(timeout);
      pollRequest = null;
      if (!signal.aborted) scheduleRefresh(delay);
    }
  }

  async function refreshDetails(event) {
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    event.preventDefault();
    if (refreshingDetails) return;

    refreshingDetails = true;
    setRefreshDestination();
    refreshLink.setAttribute("aria-busy", "true");
    const controller = new AbortController();
    const timeout = setTimeout(() => controller.abort(), requestTimeout);
    try {
      const next = await fetchOverview(new URL(refreshLink.href), controller.signal);
      history.replaceState(history.state, "", next.url);
      lifetime.abort();
      pollRequest?.abort();
      clearTimeout(staleTimer);
      clearTimeout(refreshTimer);
      resizeObserver.disconnect();

      main.replaceWith(next.main);
      startLiveOverview();
      focusRefreshedOverview(next.url);
    } catch {
      if (signal.aborted) return;
      if (Date.now() - lastUpdate >= staleAfter) markSummaryStale();
      showRefreshStatus("Details refresh failed. Retrying connection", false, true);
      if (!pollRequest) scheduleRefresh(retryInterval);
    } finally {
      clearTimeout(timeout);
      refreshingDetails = false;
      refreshLink.removeAttribute("aria-busy");
    }
  }

  function updateBarHeight() {
    document.documentElement.style.setProperty("--details-bar-height", `${detailsBar.offsetHeight}px`);
  }

  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState !== "visible") return;
    const age = Date.now() - lastUpdate;
    if (age >= staleAfter) markSummaryStale();
    if (age >= refreshInterval) refreshSummary();
  }, { signal });

  const resizeObserver = new ResizeObserver(updateBarHeight);
  resizeObserver.observe(detailsBar);
  updateBarHeight();
  for (const event of ["focus", "pointerdown"]) {
    refreshLink.addEventListener(event, setRefreshDestination, { signal });
  }
  window.addEventListener("hashchange", () => {
    main.querySelector(".refresh-target")?.classList.remove("refresh-target");
    setRefreshDestination();
  }, { signal });
  refreshLink.addEventListener("click", refreshDetails, { signal });
  retryButton.addEventListener("click", () => refreshSummary(true), { signal });
  unhealthyLink.addEventListener("blur", () => {
    unhealthyLink.hidden = Number(counters.unhealthy.textContent) === 0;
  }, { signal });

  showRefreshStatus("Updates every 60 seconds", true, false);
  scheduleStaleStatus();
  scheduleRefresh(refreshInterval);
}

startLiveOverview();
