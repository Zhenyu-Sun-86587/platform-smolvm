declare module "@novnc/novnc" {
  export default class RFB extends EventTarget {
    constructor(element: HTMLElement, channel: WebSocket)
    scaleViewport: boolean
    resizeSession: boolean
    focus(): void
    disconnect(): void
    clipboardPasteFrom(text: string): void
    sendCredentials(values: Record<string, string>): void
  }
}
