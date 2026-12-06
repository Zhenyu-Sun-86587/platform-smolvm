import { useEffect, useRef, useState } from "react"
import type { RefObject } from "react"
import type { ComputerDisplay } from "../../../../sdk/typescript/src/computer"
import { computer } from "./desktop-connection"
import type { ViewerSession } from "./desktop-connection"

export function useDesktopDisplay(machine: string, session: ViewerSession | undefined, surface: RefObject<HTMLDivElement | null>) {
  const viewer = session?.desktop_session_id
  const binding = session?.binding_generation
  const execution = session?.execution_epoch
  const [dimensions, setDimensions] = useState<{ width: number; height: number }>()
  const [observed, setObserved] = useState<{ viewer: string; display: ComputerDisplay }>()
  const [resizeError, setResizeError] = useState<unknown>()
  const accepted = useRef<{ viewer: string; key: string } | undefined>(undefined)
  const display = observed && observed.viewer === viewer ? observed.display : undefined

  useEffect(() => {
    if (!viewer || !surface.current) return
    const observer = new ResizeObserver(([entry]) => {
      if (!entry.contentRect.width || !entry.contentRect.height) return
      setDimensions({
        width: Math.max(320, Math.min(5120, Math.round(entry.contentRect.width))),
        height: Math.max(200, Math.min(2880, Math.round(entry.contentRect.height))),
      })
    })
    observer.observe(surface.current)
    return () => observer.disconnect()
  }, [viewer, surface])

  useEffect(() => {
    if (!viewer) return
    const currentViewer = viewer
    setResizeError(undefined)
    const control = new AbortController()
    let timer: number | undefined
    let inFlight = false
    const schedule = () => {
      clearTimeout(timer)
      if (!control.signal.aborted && document.visibilityState === "visible") {
        timer = window.setTimeout(update, 2500)
      }
    }
    function update() {
      if (control.signal.aborted || inFlight || document.visibilityState !== "visible") return
      clearTimeout(timer)
      inFlight = true
      void computer.display(machine, AbortSignal.any([control.signal, AbortSignal.timeout(5000)])).then(response => {
        if (control.signal.aborted || response.binding_generation !== binding || response.execution_epoch !== execution) return
        setObserved(previous => previous?.viewer === currentViewer &&
          previous.display.display_generation > response.display_generation ? previous : { viewer: currentViewer, display: response })
      }).catch(() => {}).finally(() => {
        inFlight = false
        schedule()
      })
    }
    const onVisible = () => {
      if (document.visibilityState === "visible") {
        update()
      } else {
        clearTimeout(timer)
      }
    }
    document.addEventListener("visibilitychange", onVisible)
    update()
    return () => {
      control.abort()
      clearTimeout(timer)
      document.removeEventListener("visibilitychange", onVisible)
    }
  }, [machine, viewer, binding, execution])

  const generation = display?.display_generation
  const width = dimensions?.width
  const height = dimensions?.height

  useEffect(() => {
    if (!viewer || !width || !height || !display || generation === undefined) return
    if (display.held) {
      accepted.current = undefined
      setResizeError(undefined)
      return
    }
    const key = `${width}x${height}`
    if (accepted.current?.viewer === viewer && accepted.current.key === key ||
        display.width === width && display.height === height) return
    const request = new AbortController()
    const timer = window.setTimeout(() => {
      void computer.resizeViewer(viewer, width, height, generation, request.signal).then(response => {
        if (request.signal.aborted) return
        if (!response.held) accepted.current = { viewer, key }
        if (response.binding_generation === binding && response.execution_epoch === execution) {
          setObserved(previous => previous?.viewer === viewer &&
            previous.display.display_generation > response.display_generation ? previous : { viewer, display: response })
        }
        setResizeError(undefined)
      }).catch(error => {
        if (!request.signal.aborted) setResizeError(error)
      })
    }, 250)
    return () => { clearTimeout(timer); request.abort() }
  }, [viewer, generation, display?.held, display?.width, display?.height, width, height, binding, execution])

  return { display, resizeError: viewer ? resizeError : undefined }
}
