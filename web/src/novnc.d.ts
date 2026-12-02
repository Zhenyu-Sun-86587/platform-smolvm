declare module "@novnc/novnc" {
  export default class RFB extends EventTarget {
    constructor(element: HTMLElement, channel: WebSocket)
    background: string
    _handleDataRect(): boolean
    _framebufferUpdate(): boolean
    _display: { flush(): Promise<void> }
    scaleViewport: boolean
    resizeSession: boolean
    focus(): void
    disconnect(): void
    clipboardPasteFrom(text: string): void
    sendCredentials(values: Record<string, string>): void
  }
}
