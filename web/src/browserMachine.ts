// A machine that runs in this browser (machines.kind: browser).
//
// Where an installation's machines run in their owners' browsers, the control
// plane has nothing to start: the machine is booted by a page of the
// machines' own address, which keeps its disk in the browser's storage. The
// console holds that page in a frame nobody sees, for as long as the console
// is open, and tells it what the machine API would otherwise be told — start,
// stop, the folders. The rest of the console does not know the difference:
// api.ts sends the machine's calls here when the server says that is the
// kind of machine there is.
//
// The frame is another origin, like everything of a machine: the two talk in
// messages, and each checks who the other is. The agent is not shown in this
// frame. It answers at the machine's address, served out of the machine by
// that address's service worker, and the Machine page frames it from there
// as it frames a container machine's.

import type { MachineFolder, MachineWorkspace, OpenFolder } from './api.ts'

/** What the page that runs the machine says of it. */
export interface BrowserMachineStatus {
  state: 'absent' | 'stopped' | 'starting' | 'running' | 'failed'
  message: string
  /** Bytes of the machine image fetched so far, while it is fetched. */
  progress: { done: number; total: number } | null
  startedAt: string
  signInExpires: string
  /** What a stopped machine's disk held when it last ran. */
  folders: MachineFolder[]
  open: string
  /** False in a browser that cannot run a machine; message says why. */
  supported: boolean
}

/** A refusal, with the status the machine API would have answered. */
export class BrowserMachineError extends Error {
  status: number
  constructor(status: number, message: string) {
    super(message)
    this.status = status
  }
}

// Where the page that runs a machine is, on the machines' address
// (config.BrowserMachineAssets).
const PAGE = '/.donkey/vm/'

// How long the page may take to load and say it is there, and to answer.
// Opening an app's source fetches and unpacks it first; stopping waits for
// the machine to shut down.
const READY_MS = 20_000
const ANSWER_MS = 30_000
const SLOW_MS = 200_000

type Waiting = { resolve: (value: unknown) => void; reject: (err: Error) => void; timer: number }

class BrowserMachine {
  readonly url: string
  readonly origin: string
  private frame: HTMLIFrameElement | null = null
  private ready: Promise<void> | null = null
  private waiting = new Map<number, Waiting>()
  private next = 1
  private last: BrowserMachineStatus | null = null
  private listeners = new Set<() => void>()

  constructor(url: string) {
    this.url = url
    this.origin = new URL(url).origin
    window.addEventListener('message', (event) => this.receive(event))
    // The machine runs in this tab: leaving the console ends it, which is
    // worth a question while it runs.
    window.addEventListener('beforeunload', (event) => {
      if (this.last?.state === 'running' || this.last?.state === 'starting') event.preventDefault()
    })
  }

  /** Told when the machine's state changes, without being asked. */
  subscribe(listener: () => void): () => void {
    this.listeners.add(listener)
    return () => this.listeners.delete(listener)
  }

  // The frame, once its page has said it listens. A page that never does —
  // a sign-in that could not be completed in a frame, say — is loaded again
  // the next time something is asked of it.
  private page(): Promise<void> {
    if (this.ready) return this.ready
    const frame = document.createElement('iframe')
    frame.title = 'Your machine'
    frame.setAttribute('aria-hidden', 'true')
    frame.tabIndex = -1
    frame.style.cssText = 'position:fixed;left:0;top:0;width:0;height:0;border:0;visibility:hidden'
    frame.src = this.origin + PAGE
    this.frame = frame
    const ready = new Promise<void>((resolve, reject) => {
      const timer = window.setTimeout(() => {
        if (this.frame === frame) {
          this.frame = null
          this.ready = null
          frame.remove()
        }
        reject(
          new BrowserMachineError(
            502,
            `Your machine's page isn't answering. Open ${this.origin}${PAGE} in a tab of its own once, then come back.`,
          ),
        )
      }, READY_MS)
      this.arrived = () => {
        window.clearTimeout(timer)
        resolve()
      }
    })
    this.ready = ready
    document.body.appendChild(frame)
    return ready
  }

  private arrived: () => void = () => {}

  private receive(event: MessageEvent) {
    if (!this.frame || event.origin !== this.origin || event.source !== this.frame.contentWindow) return
    const message = event.data
    if (!message || message.donkey !== 'machine') return
    if (message.event === 'ready') {
      this.arrived()
      return
    }
    if (message.event === 'state') {
      const before = this.last
      this.last = message.state as BrowserMachineStatus
      // The image's progress comes every few megabytes; who watches asks.
      if (!before || before.state !== this.last.state || before.open !== this.last.open) {
        for (const listener of this.listeners) listener()
      }
      return
    }
    const waiting = this.waiting.get(message.id)
    if (!waiting) return
    this.waiting.delete(message.id)
    window.clearTimeout(waiting.timer)
    if (message.error) waiting.reject(new BrowserMachineError(message.error.status || 500, message.error.message))
    else waiting.resolve(message.result)
  }

  private async ask<T>(op: string, args: object = {}, patience = ANSWER_MS): Promise<T> {
    await this.page()
    const id = this.next++
    return new Promise<T>((resolve, reject) => {
      const timer = window.setTimeout(() => {
        this.waiting.delete(id)
        reject(new BrowserMachineError(504, "Your machine's page did not answer."))
      }, patience)
      this.waiting.set(id, { resolve: resolve as (value: unknown) => void, reject, timer })
      this.frame?.contentWindow?.postMessage({ donkey: 'machine', id, op, ...args }, this.origin)
    })
  }

  private note = (status: BrowserMachineStatus) => (this.last = status)

  status = () => this.ask<BrowserMachineStatus>('status').then(this.note)

  /**
   * Starts the machine, and starts one that runs again — a fresh sign-in,
   * and the installation's current image, as for any machine. It answers as
   * soon as the start is under way.
   */
  async start(): Promise<BrowserMachineStatus> {
    const now = await this.status()
    if (!now.supported) throw new BrowserMachineError(409, now.message || 'This browser cannot run a machine.')
    if (now.state === 'running' || now.state === 'starting') await this.stop()
    return this.ask<BrowserMachineStatus>('start').then(this.note)
  }

  stop = () => this.ask<BrowserMachineStatus>('stop', {}, SLOW_MS).then(this.note)
  remove = () => this.ask<BrowserMachineStatus>('delete', {}, SLOW_MS).then(this.note)
  workspace = () => this.ask<MachineWorkspace>('workspace')
  open = (request: OpenFolder) => this.ask<MachineWorkspace>('open', request, SLOW_MS)
}

let machine: BrowserMachine | null = null

/** The machine of this browser, by the machines' address (Machine.url). */
export function browserMachine(url: string): BrowserMachine {
  if (!machine || machine.url !== url) machine = new BrowserMachine(url)
  return machine
}

/** The machine, where the console has met one. */
export const currentBrowserMachine = () => machine

/** "Fetching the machine image — 120 of 1,077 MB": the status's message. */
export function browserMachineMessage(status: BrowserMachineStatus): string {
  const { message, progress } = status
  if (!progress || progress.done <= 0) return message
  const mb = (bytes: number) => Math.round(bytes / (1 << 20)).toLocaleString()
  const amount = progress.total > 0 ? `${mb(progress.done)} of ${mb(progress.total)} MB` : `${mb(progress.done)} MB`
  return message ? `${message} ${amount}` : amount
}
