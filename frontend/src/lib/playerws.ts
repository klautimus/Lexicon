import { api, SpotifyDevice } from "./api";

export interface PlayerCommand {
  type: string;
  track_id?: number;
  position?: number;
  target?: string;
  playing?: boolean;
  track?: any;
  duration?: number;
  device?: string;
  tracks?: any[];
  queue?: any[];
  currentTrack?: any;
  start_index?: number;
}

export interface PlayerState {
  type: "state";
  playing: boolean;
  track: any;
  position: number;
  duration: number;
  device: string;
}

export interface DeviceList {
  type: "devices";
  list: Array<{
    id: string;
    name: string;
    type: "player" | "controller" | "spotify";
    active: boolean;
  }>;
}

export interface PromotedMessage {
  type: "promoted";
  queue?: any[];
  currentTrack?: any;
  tracks?: any[];
  track?: any;
  position?: number;
  start_index?: number;
}

export interface DemotedMessage {
  type: "demoted";
}

export interface ErrorMessage {
  type: "error";
  track?: {
    code?: string;
    message?: string;
  };
}

type MessageHandler = (msg: PlayerState | DeviceList) => void;
type ErrorHandler = (msg: ErrorMessage) => void;

const WS_RETRY_DELAY = 3000;
const WS_MAX_RETRIES = 10;

export class PlayerWebSocket {
  private ws: WebSocket | null = null;
  private deviceID: string;
  private role: "player" | "controller";
  private name: string;
  private url: string;
  private retries = 0;
  private handlers: MessageHandler[] = [];
  private stateHandlers: MessageHandler[] = [];
  private deviceHandlers: MessageHandler[] = [];
  private promotedHandlers: ((msg: PromotedMessage) => void)[] = [];
  private demotedHandlers: (() => void)[] = [];
  private transferHandlers: ((msg: any) => void)[] = [];
  private errorHandlers: ErrorHandler[] = [];
  private intentionalClose = false;
  private connectionID = 0;
  private lastDeviceList: DeviceList | null = null;

  constructor(role?: "player" | "controller") {
    this.deviceID = localStorage.getItem("playerDeviceID") || this.generateID();
    localStorage.setItem("playerDeviceID", this.deviceID);

    // Default to controller; caller can override to "player" before connect().
    this.role = role || "controller";

    this.name = this.detectName();

    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    const token = localStorage.getItem("lexicon_session");
    let wsUrl = `${proto}//${location.host}/api/ws/player?deviceID=${this.deviceID}&role=${this.role}&name=${encodeURIComponent(this.name)}`;
    if (token) {
      wsUrl += `&token=${encodeURIComponent(token)}`;
    }
    this.url = wsUrl;
    this.setupVisibilityHandler();
  }

  private generateID(): string {
    return "dev-" + Math.random().toString(36).substring(2, 10);
  }

  private detectName(): string {
    const ua = navigator.userAgent;
    if (/iPhone/.test(ua)) return "iPhone";
    if (/iPad/.test(ua)) return "iPad";
    if (/Android/.test(ua)) return "Android Device";
    if (/Windows/.test(ua)) return "Windows PC";
    if (/Mac/.test(ua)) return "Mac";
    return "Browser";
  }

  connect(): void {
    this.intentionalClose = false;
    const connID = ++this.connectionID;
    try {
      this.ws = new WebSocket(this.url);
      this.ws.onopen = () => {
        if (connID !== this.connectionID) return; // stale connection
        console.log("[playerws] connected as", this.role);
        this.retries = 0;
      };
      this.ws.onmessage = (ev) => {
        if (connID !== this.connectionID) return; // stale connection
        try {
          const msg = JSON.parse(ev.data);
          if (msg.type === "state") {
            this.stateHandlers.forEach((h) => h(msg));
          } else if (msg.type === "devices") {
            this.lastDeviceList = msg;
            this.deviceHandlers.forEach((h) => h(msg));
          } else if (msg.type === "promoted") {
            this.promotedHandlers.forEach((h) => h(msg));
          } else if (msg.type === "demoted") {
            this.demotedHandlers.forEach((h) => h());
          } else if (msg.type === "transfer") {
            this.transferHandlers.forEach((h) => h(msg));
          } else if (msg.type === "error") {
            this.errorHandlers.forEach((h) => h(msg));
          }
          this.handlers.forEach((h) => h(msg));
        } catch {
          /* ignore parse errors */
        }
      };
      this.ws.onclose = () => {
        if (connID !== this.connectionID) return; // stale, don't retry
        if (!this.intentionalClose && this.retries < WS_MAX_RETRIES) {
          this.retries++;
          setTimeout(() => this.connect(), WS_RETRY_DELAY);
        }
      };
      this.ws.onerror = () => {
        /* onclose will fire next */;
      };
    } catch {
      /* WebSocket not available */
    }
  }

  /**
   * Handle visibility change — reconnect when the page becomes visible again.
   * Mobile browsers often terminate background WebSocket connections; this
   * ensures we re-establish the connection when the user returns.
   */
  private setupVisibilityHandler(): void {
    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "visible") {
        // If the connection is dead or was never established, reconnect
        if (!this.ws || this.ws.readyState === WebSocket.CLOSED || this.ws.readyState === WebSocket.CLOSING) {
          this.retries = 0;
          this.connect();
        }
      }
    });
  }

  disconnect(): void {
    this.intentionalClose = true;
    if (this.ws) {
      this.ws.close();
      this.ws = null;
    }
  }

  send(cmd: PlayerCommand): void {
    if (this.ws && this.ws.readyState === WebSocket.OPEN) {
      this.ws.send(JSON.stringify(cmd));
    }
  }

  play(trackId: number): void {
    this.send({ type: "play", track_id: trackId, position: 0 });
  }

  pause(): void {
    this.send({ type: "pause" });
  }

  resume(): void {
    this.send({ type: "resume" });
  }

  next(): void {
    this.send({ type: "next" });
  }

  prev(): void {
    this.send({ type: "prev" });
  }

  seek(position: number): void {
    this.send({ type: "seek", position });
  }

  transfer(target: string, queue?: any[], currentTrack?: any, position?: number): void {
    this.send({ type: "transfer", target, queue, currentTrack, position });
  }

  onState(handler: MessageHandler): void {
    this.stateHandlers.push(handler);
  }

  offState(handler: MessageHandler): void {
    this.stateHandlers = this.stateHandlers.filter((h) => h !== handler);
  }

  onDevices(handler: MessageHandler): void {
    this.deviceHandlers.push(handler);
  }

  offDevices(handler: MessageHandler): void {
    this.deviceHandlers = this.deviceHandlers.filter((h) => h !== handler);
  }

  onPromoted(handler: (msg: PromotedMessage) => void): void {
    this.promotedHandlers.push(handler);
  }

  offPromoted(handler: (msg: PromotedMessage) => void): void {
    this.promotedHandlers = this.promotedHandlers.filter((h) => h !== handler);
  }

  onDemoted(handler: () => void): void {
    this.demotedHandlers.push(handler);
  }

  offDemoted(handler: () => void): void {
    this.demotedHandlers = this.demotedHandlers.filter((h) => h !== handler);
  }

  onTransfer(handler: (msg: any) => void): void {
    this.transferHandlers.push(handler);
  }

  offTransfer(handler: (msg: any) => void): void {
    this.transferHandlers = this.transferHandlers.filter((h) => h !== handler);
  }

  onError(handler: ErrorHandler): void {
    this.errorHandlers.push(handler);
  }

  offError(handler: ErrorHandler): void {
    this.errorHandlers = this.errorHandlers.filter((h) => h !== handler);
  }

  getDeviceID(): string {
    return this.deviceID;
  }

  getRole(): string {
    return this.role;
  }

  setRole(role: "player" | "controller"): void {
    this.role = role;
    // Rebuild the URL with the new role so the next connect() uses the right role
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    const token = localStorage.getItem("lexicon_session");
    let wsUrl = `${proto}//${location.host}/api/ws/player?deviceID=${this.deviceID}&role=${this.role}&name=${encodeURIComponent(this.name)}`;
    if (token) {
      wsUrl += `&token=${encodeURIComponent(token)}`;
    }
    this.url = wsUrl;
  }

  isPlayer(): boolean {
    return this.role === "player";
  }

  getLastDeviceList(): DeviceList | null {
    return this.lastDeviceList;
  }

  requestDevices(): void {
    this.send({ type: "get_devices" });
  }
}

// Singleton
let instance: PlayerWebSocket | null = null;

export function getPlayerWebSocket(): PlayerWebSocket {
  if (!instance) {
    instance = new PlayerWebSocket();
  }
  return instance;
}

// Fetch Spotify Connect devices
export async function fetchSpotifyDevices(): Promise<SpotifyDevice[]> {
  try {
    return await api.spotifyDevices();
  } catch {
    return [];
  }
}

// Transfer Spotify playback to a device
export async function transferSpotifyPlayback(deviceId: string, play: boolean): Promise<boolean> {
  try {
    await api.spotifyTransfer(deviceId, play);
    return true;
  } catch {
    return false;
  }
}
