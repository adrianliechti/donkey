// The page that runs a machine in its owner's browser (machines.kind:
// browser).
//
// A machine here is what a container machine is — the image's userland, the
// donkey CLI signed in as its owner, the coding agent — booted by an
// emulator (roomette) in this tab. Its disk is a file of this origin's
// private storage, so it is there again the next time; its root is the
// installation's disk image, of which the browser keeps a copy. donkey-server
// hands out the image and a session, and dials the machine's connections:
// the machine has no network of its own, so each connection its programs
// make arrives here as a stream and goes on over a WebSocket.
//
// The console holds this page in a frame nobody sees, and tells it what to
// do (see serve() below): the console draws the state, the folders and the
// buttons, and shows the agent from the machine's address itself, as it does
// for a container machine. Opened on its own, the page has a small bar with
// the same controls and shows the agent under it.

import { boot, disks } from "/.donkey/vm/roomette/roomette.js";

const ASSETS = "/.donkey/vm/";
// The machine's front door, as `donkey machine serve` has it
// (config.MachinePort). The service worker answers with it for every
// address of this origin but the page's own, so the agent behind it is at
// the origin's root, where it is on a container machine's address.
const DOOR = 8080;
// A stream to this port of the machine asks it to shut down
// (config.BrowserMachineStopPort).
const STOP = 4101;

// How long the machine's door may take to answer after its kernel started,
// and the machine to shut down before it is switched off.
const DOOR_PATIENCE = 180_000;
const STOP_PATIENCE = 20_000;

const encoder = new TextEncoder();
const decoder = new TextDecoder();
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

// The console is the page this one is framed by. The gateway lets nothing
// else frame it but the machine's own pages, which are told apart here: a
// page of this origin is the machine's, and gives no orders.
const parentOrigin = window.parent === window ? null : (location.ancestorOrigins?.[0] ?? origin(document.referrer));
const consoleOrigin = parentOrigin && parentOrigin !== location.origin ? parentOrigin : null;

function origin(address) {
  try {
    return new URL(address).origin;
  } catch {
    return null;
  }
}

// What the console, and the bar, show of the machine.
const machine = {
  // absent (no disk in this browser), stopped, starting, running, or failed
  // (the last start did not work; message says why).
  state: "absent",
  message: "",
  // {done, total} in bytes while the disk image is fetched.
  progress: null,
  startedAt: "",
  signInExpires: "",
  // The folders the disk held when the machine last ran, for a stopped one.
  folders: [],
  // The folder the agent has open, once it answers in it.
  open: "",
  // false in a browser that cannot run a machine.
  supported: true,
  egress: "",
  memory: 0,
  storage: 0,
};

// The running machine, and what belongs to it.
let info = null;
let vm = null;
let session = null;
let listener = null;
let keeping = null;
let lock = null;
let busy = null;
// Counts starts and stops, so that a start that was stopped on its way knows.
let turn = 0;
let output = "";
let shownAgent = "";

const $ = (id) => document.getElementById(id);

// ---------------------------------------------------------------- state --

function set(changes) {
  Object.assign(machine, changes);
  render();
  if (consoleOrigin) window.parent.postMessage({ donkey: "machine", event: "state", state: snapshot() }, consoleOrigin);
}

function snapshot() {
  return { ...machine, progress: machine.progress && { ...machine.progress }, folders: [...machine.folders] };
}

function render() {
  const { state } = machine;
  document.title = state === "running" ? "Machine" : `Machine — ${state}`;
  const agent = $("agent");
  const showing = !consoleOrigin && state === "running" && machine.open !== "";
  agent.hidden = !showing;
  $("idle").hidden = showing;
  $("message").textContent = machine.message || {
    absent: consoleOrigin ? "" : "You have no machine in this browser yet. Starting one creates it.",
    stopped: consoleOrigin ? "" : "Your machine is stopped. Its disk is kept in this browser.",
    starting: "Starting…",
    running: "Open a folder to start working in it.",
    failed: "The machine could not be started.",
  }[state];
  const progress = $("progress");
  progress.hidden = !machine.progress;
  if (machine.progress) {
    if (machine.progress.total > 0) {
      progress.max = machine.progress.total;
      progress.value = machine.progress.done;
    } else {
      progress.removeAttribute("value");
    }
  }
  $("log").hidden = output === "" || state === "running" && showing;

  // The bar, when the page stands on its own.
  $("bar").hidden = !!consoleOrigin;
  if (consoleOrigin) return;
  $("state").textContent = state;
  $("state").dataset.state = state;
  $("note").textContent = state === "running" && machine.egress ? `network: ${machine.egress}` : "";
  const running = state === "running";
  const idle = state === "absent" || state === "stopped" || state === "failed";
  $("start").hidden = !idle || !machine.supported;
  $("stop").hidden = !(running || state === "starting");
  $("delete").hidden = !(state === "stopped" || state === "failed");
  for (const id of ["folders", "open", "name", "create"]) $(id).hidden = !running;
}

function printed(bytes) {
  output += decoder.decode(bytes, { stream: true });
  if (output.length > 256 << 10) output = output.slice(-(192 << 10));
  const pre = $("output");
  if (!$("log").hidden && $("log").open) {
    pre.textContent = output;
    pre.scrollTop = pre.scrollHeight;
  }
}

// --------------------------------------------------------- donkey-server --

async function api(path, init = {}) {
  let res;
  try {
    res = await fetch(ASSETS + path, {
      cache: "no-store",
      ...init,
      headers: { ...(init.body ? { "Content-Type": "application/json" } : {}), ...init.headers },
    });
  } catch {
    // The gateway answers a sign-in that ran out with a redirect to the
    // identity provider, which a request of this page cannot follow.
    const err = new Error("donkey is not answering — your sign-in may have run out. Reload the page.");
    err.status = 0;
    throw err;
  }
  let data = null;
  try {
    data = await res.json();
  } catch {
    // Not JSON: an error page of something in between.
  }
  if (!res.ok) {
    const err = new Error(data?.error || `donkey answered ${res.status}`);
    err.status = res.status;
    throw err;
  }
  return data;
}

const dataDisk = () => `data-${info.id}`;
const rootDisk = (version) => `root-${version}`;
const foldersKey = () => `donkey-machine-folders-${info.id}`;

function remembered() {
  try {
    const folders = JSON.parse(localStorage.getItem(foldersKey()) || "[]");
    return Array.isArray(folders) ? folders : [];
  } catch {
    return [];
  }
}

// Whether this browser can run a machine at all: the emulator's guest CPU
// needs WebAssembly that can wait for the page (JSPI), and the disk the
// origin's private file system.
function unsupported() {
  if (typeof WebAssembly !== "object" || typeof WebAssembly.Suspending !== "function") {
    return "A machine in the browser needs a current Chrome or Edge: this browser cannot run its emulator.";
  }
  if (!navigator.storage?.getDirectory || !("serviceWorker" in navigator) || typeof WebSocketStream !== "function") {
    return "A machine in the browser needs a current Chrome or Edge, and not a private window: this one keeps no disk for it.";
  }
  return "";
}

// load finds out what there is: the installation's settings, and whether
// this browser holds a disk for the machine.
async function load() {
  try {
    info = await api("info");
  } catch (err) {
    set({ state: "absent", message: err.message, supported: false });
    return;
  }
  const why = unsupported();
  let stored = [];
  if (!why) {
    try {
      stored = await disks.list();
    } catch {
      // No storage to look into: nothing is there.
    }
  }
  const has = stored.some((disk) => disk.name === dataDisk());
  set({
    state: has ? "stopped" : "absent",
    message: why || (info.ready ? "" : info.message || ""),
    supported: !why,
    folders: has ? remembered() : [],
    egress: info.egress,
    memory: info.memory,
    storage: info.storage,
  });
}

// ---------------------------------------------------------------- start --

// One thing at a time: a start, a stop or a delete.
function exclusive(what) {
  if (busy) return busy;
  busy = what().finally(() => {
    busy = null;
  });
  return busy;
}

function start() {
  if (machine.state === "running" || machine.state === "starting") return busy || Promise.resolve();
  return exclusive(async () => {
    const mine = ++turn;
    output = "";
    set({ state: "starting", message: "Starting…", progress: null, open: "" });
    try {
      await bringUp(() => {
        if (turn !== mine) throw new Error("stopped");
      });
      set({ state: "running", message: "", progress: null, startedAt: session.started, signInExpires: session.signInExpires });
    } catch (err) {
      // Stopped on its way: what it had got to is taken down again, and the
      // stop has said what there is now.
      const stopped = turn !== mine;
      await tearDown(false);
      if (stopped) return;
      const has = info ? (await disks.list().catch(() => [])).some((disk) => disk.name === dataDisk()) : false;
      set({ state: "failed", message: err.message || String(err), progress: null, folders: has ? remembered() : [] });
    }
  });
}

// bringUp starts the machine. going() ends it, by throwing, once the start
// has been stopped: it is asked after everything that takes a while.
async function bringUp(going) {
  const why = unsupported();
  if (why) throw new Error(why);
  // The installation may still be fetching the image itself.
  for (let waited = 0; ; waited += 3000) {
    info = await api("info");
    going();
    if (info.ready) break;
    if (waited > 15 * 60_000 || !/being fetched/.test(info.message || "")) {
      throw new Error(info.message || "This installation has no machine to start.");
    }
    set({ message: info.message });
    await sleep(3000);
  }
  // The disk is one file, and one machine writes to it.
  lock = await hold(`donkey-machine-${info.id}`);
  if (!lock) throw new Error("Your machine is already running in another tab or window of this browser.");
  going();

  const root = await image(info.image);
  going();
  set({ message: "Starting…", progress: null });
  session = await api("session", { method: "POST" });
  going();
  // Ask the browser not to drop the disk when space runs short. It may say
  // no; the machine runs either way.
  await disks.persist().catch(() => false);

  set({ message: "Booting…" });
  vm = await boot({
    memory: info.memory,
    disks: [
      { opfs: root, readOnly: true },
      { opfs: dataDisk(), format: "data", size: info.storage },
    ],
    // The machine's environment — what a container machine is started with
    // — as a file of its root that is there for this boot only.
    files: {
      "kw/layer/etc/": null,
      "kw/layer/etc/donkey/": null,
      "kw/layer/etc/donkey/machine.json": JSON.stringify(session.env),
    },
  });
  const booted = vm;
  going();
  vm.addEventListener("output", (event) => printed(event.data));
  vm.exited.then((code) => gone(booted, code));
  // The machine's connections, and its pages: what its front door serves
  // answers on this address.
  listener = vm.listen(info.port, relay);
  await vm.serve({ serviceWorker: `${ASSETS}sw.js`, scope: "/" });

  set({ message: "Waiting for the machine…" });
  const deadline = Date.now() + DOOR_PATIENCE;
  for (;;) {
    going();
    if (vm !== booted) throw new Error("The machine stopped while it was starting." + tail());
    try {
      noteWorkspace(await door("GET"));
      break;
    } catch (err) {
      if (Date.now() > deadline) throw new Error("The machine did not come up: its front door is not answering." + tail());
      await sleep(500);
    }
  }
  keeping = setInterval(keep, Math.max(30, info.keep || 180) * 1000);
}

// What the machine printed last, for a start that failed.
function tail() {
  const lines = output.trimEnd().split("\n").slice(-3).join(" · ").trim();
  return lines ? ` It printed: ${lines}` : "";
}

// hold takes a lock that lasts until release() or until the page is gone,
// or answers null when another page has it.
function hold(name) {
  if (!navigator.locks) return Promise.resolve({ release() {} });
  return new Promise((resolve) => {
    navigator.locks.request(name, { ifAvailable: true }, (held) => {
      if (!held) {
        resolve(null);
        return undefined;
      }
      return new Promise((release) => resolve({ release }));
    });
  });
}

// image makes sure the browser holds the installation's disk image, and
// answers the name of the disk that is it.
async function image({ version, size }) {
  const name = rootDisk(version);
  const stored = await disks.list();
  const have = stored.find((disk) => disk.name === name);
  if (have && have.stored > 0 && (!size || have.stored === size)) return name;
  // An older image, or one that did not arrive whole, makes room first.
  for (const disk of stored) {
    if (disk.name.startsWith("root-")) await disks.remove(disk.name);
  }
  set({ message: "Fetching the machine image — once, then this browser keeps it.", progress: { done: 0, total: size || 0 } });
  const res = await fetch(`${ASSETS}image?v=${encodeURIComponent(version)}`, { cache: "no-store" });
  if (!res.ok || !res.body) {
    const answer = await res.json().catch(() => null);
    throw new Error(answer?.error || `The machine image could not be fetched (${res.status}).`);
  }
  let done = 0;
  let shown = 0;
  const counted = res.body.pipeThrough(new TransformStream({
    transform(chunk, controller) {
      done += chunk.byteLength;
      if (done - shown >= 4 << 20) {
        shown = done;
        set({ progress: { done, total: size || 0 } });
      }
      controller.enqueue(chunk);
    },
  }));
  try {
    await disks.import(name, counted);
  } catch (err) {
    await disks.remove(name).catch(() => {});
    if (err?.name === "QuotaExceededError") {
      throw new Error("This browser has no room for the machine image. Free some disk space, then start again.");
    }
    throw new Error(`The machine image did not arrive whole: ${err?.message || err}`);
  }
  if (size && done !== size) {
    await disks.remove(name).catch(() => {});
    throw new Error("The machine image did not arrive whole. Start again.");
  }
  return name;
}

// ------------------------------------------------------------- the door --

// door asks the machine's front door about its workspace, the way
// donkey-server asks a container machine: over a stream to the machine's
// loopback, with the control credential this start was given. HTTP/1.0, so
// that the answer simply ends where the connection does.
async function door(method, body, patience = 10_000) {
  if (!vm) throw refused(409, "Your machine isn't running — start it first.");
  const payload = body === undefined ? null : encoder.encode(JSON.stringify(body));
  let head = `${method} /.donkey/control/workspace HTTP/1.0\r\nHost: localhost:${DOOR}\r\n` +
    `X-Donkey-Machine-Control: ${session.control}\r\n`;
  if (payload) head += `Content-Type: application/json\r\nContent-Length: ${payload.length}\r\n`;
  const conn = vm.connect(DOOR);
  const timer = setTimeout(() => conn.close(), patience);
  try {
    const writer = conn.writable.getWriter();
    await writer.write(encoder.encode(head + "\r\n"));
    if (payload) await writer.write(payload);
    const reader = conn.readable.getReader();
    const chunks = [];
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      chunks.push(value);
    }
    const text = decoder.decode(await new Blob(chunks).arrayBuffer());
    const split = text.indexOf("\r\n\r\n");
    const status = Number(/^HTTP\/1\.[01] (\d{3})/.exec(text)?.[1]);
    if (split < 0 || !status) throw new Error("The machine isn't answering — it may still be starting.");
    let answer = null;
    try {
      answer = JSON.parse(text.slice(split + 4));
    } catch {
      // The door answers its errors in JSON too; anything else is no answer.
    }
    if (status !== 200) throw refused(status, answer?.error || `The machine answered ${status}.`);
    return answer;
  } catch (err) {
    if (err.status) throw err;
    throw refused(502, "The machine isn't answering — it may still be starting, or just have stopped.");
  } finally {
    clearTimeout(timer);
    conn.close();
  }
}

function refused(status, message) {
  const err = new Error(message);
  err.status = status;
  return err;
}

// noteWorkspace keeps what the door said: the folders, for when the machine
// is stopped, and the open one, whose agent the page shows.
function noteWorkspace(status) {
  if (!status) return status;
  try {
    localStorage.setItem(foldersKey(), JSON.stringify(status.folders || []));
  } catch {
    // A full storage keeps no note; the machine has the folders.
  }
  const open = status.open && status.ready ? status.open : "";
  if (open !== shownAgent && !consoleOrigin) {
    shownAgent = open;
    // The agent starts again for each folder: so does its page.
    $("agent").src = open ? "/" : "about:blank";
  }
  if (open !== machine.open) set({ open });
  if (!consoleOrigin) listFolders(status);
  return status;
}

async function workspace() {
  return noteWorkspace(await door("GET"));
}

async function openFolder(request) {
  // Opening an app's source fetches and unpacks it first.
  return noteWorkspace(await door("POST", request, 190_000));
}

// -------------------------------------------------------------- network --

// relay hands one connection of the machine to donkey-server, which dials
// it. Bytes go as they are; "end" from either side says that side has sent
// everything, while the other may still be sending.
function relay(stream) {
  const address = new URL(`${ASSETS}net`, location.href);
  address.protocol = address.protocol === "https:" ? "wss:" : "ws:";
  const socket = new WebSocketStream(address.href);
  socket.opened.then(async ({ readable, writable }) => {
    const up = (async () => {
      const reader = stream.readable.getReader();
      const writer = writable.getWriter();
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        await writer.write(value);
      }
      await writer.write("end");
    })();
    const down = (async () => {
      const reader = readable.getReader();
      const writer = stream.writable.getWriter();
      for (;;) {
        const { value, done } = await reader.read();
        if (done) break;
        if (typeof value !== "string") await writer.write(new Uint8Array(value));
        else if (value === "end") await writer.close();
      }
    })();
    // A direction that fails takes the connection with it.
    await Promise.all([up, down]).catch(() => {});
    try {
      socket.close();
    } catch {
      // Closed already.
    }
    stream.close();
  }, () => stream.close());
}

// keep tells donkey-server the machine is still here, which is what keeps
// its model answering.
async function keep() {
  if (!vm || !session) return;
  try {
    await api("session", { method: "PUT", body: JSON.stringify({ started: session.started }) });
    if (machine.state === "running" && machine.message) set({ message: "" });
  } catch (err) {
    // A turn that was missed is made up by the next; these two are not.
    if (err.status === 409 || err.status === 401 || err.status === 403) set({ message: err.message });
  }
}

// ----------------------------------------------------------------- stop --

function stop() {
  if (machine.state !== "running" && machine.state !== "starting" && !vm) return busy || Promise.resolve();
  // A start that is under way is not waited for: it ends with the machine.
  const stopping = (async () => {
    turn++;
    set({ message: "Stopping…" });
    await tearDown(true);
    const has = info ? (await disks.list().catch(() => [])).some((disk) => disk.name === dataDisk()) : false;
    set({ state: has ? "stopped" : "absent", message: "", progress: null, open: "", startedAt: "", folders: has ? remembered() : [] });
  })();
  return stopping;
}

// tearDown ends the machine: asked to shut down first, so that it leaves its
// disk clean, then switched off.
async function tearDown(graceful) {
  const running = vm;
  const ended = session;
  vm = null;
  session = null;
  clearInterval(keeping);
  keeping = null;
  shownAgent = "";
  $("agent").src = "about:blank";
  if (running) {
    if (graceful) {
      try {
        running.connect(STOP, { vsock: true }).close();
        await Promise.race([running.exited, sleep(STOP_PATIENCE)]);
      } catch {
        // Not far enough up to be asked.
      }
    }
    listener?.close();
    listener = null;
    await running.terminate().catch(() => {});
  }
  if (ended) {
    await api("session/end", { method: "POST", body: JSON.stringify({ started: ended.started }) }).catch(() => {});
  }
  lock?.release();
  lock = null;
}

// gone is the machine ending by itself: shut down from inside, or crashed.
function gone(which, code) {
  if (vm !== which) return;
  turn++;
  const why = code === 0 ? "" : code === 253 ? "The machine's kernel stopped with an error." : code === null ? "The machine stopped unexpectedly." : "";
  tearDown(false).then(async () => {
    const has = (await disks.list().catch(() => [])).some((disk) => disk.name === dataDisk());
    set({ state: why ? "failed" : has ? "stopped" : "absent", message: why, open: "", startedAt: "", folders: has ? remembered() : [] });
  });
}

// remove deletes the machine: its disk, and with it everything on it. The
// image stays — it is the installation's, and the next machine boots it.
function remove() {
  return (async () => {
    if (vm || machine.state === "starting") await stop();
    await busy?.catch(() => {});
    if (!info) return;
    await disks.remove(dataDisk()).catch(() => {});
    try {
      localStorage.removeItem(foldersKey());
    } catch {
      // Nothing was kept.
    }
    set({ state: "absent", message: "", folders: [], open: "" });
  })();
}

// The model token goes with the page.
addEventListener("pagehide", (event) => {
  if (event.persisted || !session) return;
  navigator.sendBeacon(`${ASSETS}session/end`, new Blob([JSON.stringify({ started: session.started })], { type: "application/json" }));
});

// ---------------------------------------------------------- the console --

// serve answers the console. Each request is {donkey: "machine", id, op,
// …}; the answer carries the same id, and either result or error (with the
// status the machine API would have answered). Changes of state are sent
// without being asked for, as {donkey: "machine", event: "state", state}.
function serve() {
  const ops = {
    status: async () => snapshot(),
    start: async () => {
      // Answered at once: the start is followed through its state.
      start();
      return snapshot();
    },
    stop: async () => {
      await stop();
      return snapshot();
    },
    delete: async () => {
      await remove();
      return snapshot();
    },
    workspace: () => workspace(),
    open: (request) => openFolder({ folder: request.folder, create: request.create, source: request.source }),
    log: async () => output,
  };
  addEventListener("message", async (event) => {
    if (event.origin !== consoleOrigin || event.source !== window.parent) return;
    const request = event.data;
    if (!request || request.donkey !== "machine" || typeof request.op !== "string") return;
    const answer = { donkey: "machine", id: request.id };
    try {
      if (!Object.hasOwn(ops, request.op)) throw refused(400, `not something a machine does: ${request.op}`);
      await ready;
      answer.result = await ops[request.op](request);
    } catch (err) {
      answer.error = { message: err?.message || String(err), status: err?.status || 500 };
    }
    window.parent.postMessage(answer, consoleOrigin);
  });
  window.parent.postMessage({ donkey: "machine", event: "ready" }, consoleOrigin);
}

// -------------------------------------------------------------- the bar --

function listFolders(status) {
  const select = $("folders");
  const names = (status.folders || []).map((folder) => folder.name);
  if (names.join("\n") !== [...select.options].map((option) => option.value).join("\n")) {
    select.replaceChildren(...names.map((name) => new Option(name, name)));
  }
  if (status.open) select.value = status.open;
  $("open").disabled = names.length === 0;
}

function bar() {
  const act = (button, what) => {
    $(button).addEventListener("click", async () => {
      $(button).disabled = true;
      try {
        await what();
      } catch (err) {
        set({ message: err.message });
      } finally {
        $(button).disabled = false;
      }
    });
  };
  act("start", start);
  act("stop", stop);
  act("delete", async () => {
    if (confirm("Delete your machine and everything on its disk?")) await remove();
  });
  act("open", () => openFolder({ folder: $("folders").value }));
  act("create", async () => {
    const folder = $("name").value.trim();
    if (!folder) return;
    await openFolder({ folder, create: true });
    $("name").value = "";
  });
  $("log").addEventListener("toggle", () => {
    $("output").textContent = output;
  });
  // The folders, and whether the agent answers yet.
  setInterval(() => {
    if (machine.state === "running" && !busy) workspace().catch(() => {});
  }, 3000);
}

const ready = load();
if (consoleOrigin) serve();
else bar();
render();
