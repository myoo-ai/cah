const minute = 60_000;

function ago(date) {
  const diff = Date.now() - date.getTime();
  if (diff < minute) return "just now";
  if (diff < 60 * minute) return `${Math.round(diff / minute)} min ago`;
  if (diff < 24 * 60 * minute) return `${Math.round(diff / (60 * minute))} h ago`;
  return date.toLocaleDateString(undefined, { day: "numeric", month: "short", year: diff > 300 * 24 * 60 * minute ? "numeric" : undefined });
}

function left(date) {
  const diff = date.getTime() - Date.now();
  if (diff <= 0) return "expired";
  if (diff < minute) return "under a minute left";
  return `${Math.ceil(diff / minute)} min left`;
}

function refreshTimes(root = document) {
  for (const el of root.querySelectorAll("time[data-ago]")) el.textContent = ago(new Date(el.dateTime));
  for (const el of root.querySelectorAll("[data-left]")) el.textContent = left(new Date(el.dataset.left));
}

function toast(message) {
  const el = document.createElement("div");
  el.className = "toast";
  el.role = "status";
  el.textContent = message;
  document.body.append(el);
  setTimeout(() => el.remove(), 6000);
}

async function send(url, body) {
  const res = await fetch(url, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body ?? {}),
    signal: AbortSignal.timeout(130_000),
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || `${res.status} ${res.statusText}`);
  return data;
}

document.addEventListener("click", async (event) => {
  const post = event.target.closest("[data-post]");
  if (post) {
    if (post.dataset.confirm && !confirm(post.dataset.confirm)) return;
    post.disabled = true;
    try {
      const data = await send(post.dataset.post);
      if (data.runs) toast(data.runs.length ? `Started ${data.runs.length} run${data.runs.length > 1 ? "s" : ""}.` : "Nothing new to run.");
      else toast(post.dataset.done);
      setTimeout(() => location.reload(), 900);
    } catch (err) {
      toast(err.message);
      post.disabled = false;
    }
    return;
  }

  const decide = event.target.closest("[data-decide]");
  if (decide) {
    const item = decide.closest(".request");
    for (const b of item.querySelectorAll("button")) b.disabled = true;
    try {
      await send(decide.dataset.decide, { approve: decide.dataset.approve === "true" });
      item.remove();
      if (!document.querySelector(".request")) location.reload();
      pollPending();
    } catch (err) {
      toast(err.message);
      for (const b of item.querySelectorAll("button")) b.disabled = false;
    }
    return;
  }

  const open = event.target.closest("[data-dialog]");
  if (open) {
    document.getElementById(open.dataset.dialog)?.showModal();
    return;
  }

  const close = event.target.closest("[data-close]");
  if (close) close.closest("dialog")?.close();
});

document.addEventListener("submit", async (event) => {
  const form = event.target.closest("form[data-run]");
  if (!form) return;
  event.preventDefault();
  const error = form.querySelector(".error");
  const button = form.querySelector("[type=submit]");
  button.disabled = true;
  try {
    const run = await send(form.dataset.run, { input: form.elements.input.value });
    location.href = `/runs/${run.id}`;
  } catch (err) {
    error.textContent = err.message;
    error.hidden = false;
    button.disabled = false;
  }
});

document.addEventListener("change", (event) => {
  if (event.target.matches("[data-autosubmit]")) event.target.form.submit();
});

// follow appends the transcript steps of a running run. The server renders them with html/template, which escapes
// what agents and tools wrote.
function follow(list) {
  const source = new EventSource(list.dataset.live);
  source.onmessage = (event) => {
    list.insertAdjacentHTML("beforeend", event.data);
    if (window.innerHeight + window.scrollY >= document.body.scrollHeight - 200) {
      list.lastElementChild.scrollIntoView({ block: "end", behavior: "smooth" });
    }
  };
  source.addEventListener("end", () => {
    source.close();
    setTimeout(() => location.reload(), 600);
  });
}

async function pollPending() {
  const badge = document.querySelector("[data-pending]");
  if (!badge || document.hidden) return;
  const res = await fetch("/approvals/count", { signal: AbortSignal.timeout(10_000) }).catch(() => null);
  // offline for a moment, the next poll tries again
  if (!res?.ok) return;
  const { pending } = await res.json();
  badge.textContent = pending;
  badge.hidden = pending === 0;
}

refreshTimes();
setInterval(refreshTimes, 30_000);
setInterval(pollPending, 15_000);
const live = document.querySelector("[data-live]");
if (live) follow(live);
