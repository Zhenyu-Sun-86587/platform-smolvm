import { t } from "./i18n"
import * as Dialog from "@radix-ui/react-dialog"
import { X } from "lucide-react"
import { useLayoutEffect, useRef, useSyncExternalStore } from "react"
import type { ComponentProps, ReactNode, TouchEvent } from "react"
import { State } from "./common"
import { Skeleton } from "./daytona/skeleton"

export { Skeleton }
export const mobileQuery = "(max-width: 699.98px), (pointer: coarse) and (max-width: 1023.98px)"
function subscribeMobile(change: () => void) {
  const media = matchMedia(mobileQuery)
  media.addEventListener("change", change)
  return () => media.removeEventListener("change", change)
}
const mobileSnapshot = () => matchMedia(mobileQuery).matches
export const useMobile = () => useSyncExternalStore(subscribeMobile, mobileSnapshot)

type ButtonProps = ComponentProps<"button"> & {
  variant?: "primary" | "secondary" | "ghost" | "danger"
  size?: "sm" | "md" | "lg" | "icon"
}
export function Button({ variant = "secondary", size = "md", type = "button", className, ...props }: ButtonProps) {
  return <button data-slot="console-button" data-variant={variant} data-size={size} className={className} type={type} {...props} />
}
export function IconButton(props: ButtonProps) {
  return <Button variant="ghost" size="icon" {...props} />
}
export const StatusBadge = State

export function PageHeader({ icon, title, description, actions, children, className }: {
  icon?: ReactNode
  title: ReactNode
  description?: ReactNode
  actions?: ReactNode
  children?: ReactNode
  className?: string
}) {
  return <header className={["page-heading", className].filter(Boolean).join(" ")}>
    {icon && <div className="page-heading-icon" aria-hidden="true">{icon}</div>}
    <div className="page-heading-copy"><h1>{title}</h1>{description && <p>{description}</p>}{children}</div>
    {actions && <div className="page-heading-actions">{actions}</div>}
  </header>
}

export function EmptyState({ icon, title, description, action, children, className }: {
  icon?: ReactNode
  title: ReactNode
  description?: ReactNode
  action?: ReactNode
  children?: ReactNode
  className?: string
}) {
  return <div className={["console-empty", className].filter(Boolean).join(" ")}>
    {icon && <div className="console-empty-icon" aria-hidden="true">{icon}</div>}
    <h2>{title}</h2>{description && <div>{description}</div>}{children}{action && <div>{action}</div>}
  </div>
}

type DialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
  title: ReactNode
  description?: ReactNode
  children: ReactNode
  className?: string
  busy?: boolean
}

function restoreFocus(previous: HTMLElement | null) {
  if (previous?.isConnected && previous !== document.body) previous.focus({ preventScroll: true })
}


export function guardCoveredDialogEscape(event: KeyboardEvent, current: HTMLElement | null) {
  if (current?.getAttribute("aria-hidden") !== "true") return
  // Radix applies aria-hidden before updating which layer owns its Escape listener.
  // If Escape arrives in that window, dismiss the visible dialog through its own control.
  event.preventDefault()
  if (!(event.target instanceof Element)) return
  const dialog = event.target.closest('[role="dialog"][data-state="open"]:not([aria-hidden="true"])')
  dialog?.querySelector<HTMLButtonElement>('[data-dialog-close], [data-slot="dialog-close"]')?.click()
}

export function Modal({ open, onOpenChange, title, description, children, busy, footer, size = "sm", className }: DialogProps & {
  footer?: ReactNode
  size?: "sm" | "md" | "lg"
}) {
  const started = useRef<{ y: number; milliseconds: number } | null>(null)
  const previousFocus = useRef<HTMLElement | null>(null)
  const mobile = useMobile()
  useLayoutEffect(() => {
    if (open && document.activeElement instanceof HTMLElement) previousFocus.current = document.activeElement
  }, [open])
  const close = (open: boolean) => { if (open || !busy) onOpenChange(open) }
  const startSwipe = (event: TouchEvent) => {
    if (event.touches.length !== 1) return
    started.current = { y: event.touches[0].clientY, milliseconds: performance.now() }
  }
  const finishSwipe = (event: TouchEvent) => {
    const start = started.current
    started.current = null
    if (!start || !event.changedTouches.length) return
    const distance = event.changedTouches[0].clientY - start.y
    const duration = performance.now() - start.milliseconds
    if (distance > 110 || (distance > 42 && distance / Math.max(1, duration) > 0.55)) close(false)
  }
  return <Dialog.Root open={open} onOpenChange={close}>
    <Dialog.Portal>
      <Dialog.Overlay className="console-overlay" />
      <Dialog.Content
        className={["console-modal", className].filter(Boolean).join(" ")}
        data-size={size}
        {...(description ? {} : { "aria-describedby": undefined })}
        onCloseAutoFocus={event => { event.preventDefault(); restoreFocus(previousFocus.current) }}
        onEscapeKeyDown={event => { if (busy) event.preventDefault() }}
        onInteractOutside={event => { if (busy) event.preventDefault() }}
      >
        {mobile && <div className="console-modal-handle" aria-hidden="true" onTouchStart={startSwipe} onTouchEnd={finishSwipe} onTouchCancel={() => { started.current = null }}><span /></div>}
        <div className="console-modal-header">
          <Dialog.Title>{title}</Dialog.Title>
          <Dialog.Close asChild><IconButton aria-label={t("Close dialog")} data-dialog-close disabled={busy}><X size={17} /></IconButton></Dialog.Close>
          {description && <Dialog.Description>{description}</Dialog.Description>}
        </div>
        <div className="console-modal-body">{children}</div>
        {footer && <div className="console-modal-footer">{footer}</div>}
      </Dialog.Content>
    </Dialog.Portal>
  </Dialog.Root>
}

export function DetailDrawer({ open, onOpenChange, title, children, className }: DialogProps) {
  const previousFocus = useRef<HTMLElement | null>(null)
  const content = useRef<HTMLDivElement>(null)
  return <Dialog.Root open={open} onOpenChange={onOpenChange}>
    <Dialog.Portal>
      <Dialog.Overlay className="console-overlay console-detail-overlay" />
      <Dialog.Content
        className={["console-detail", className].filter(Boolean).join(" ")}
        aria-describedby={undefined}
        ref={content}
        onOpenAutoFocus={event => {
          previousFocus.current = document.activeElement as HTMLElement | null
          event.preventDefault()
          content.current?.focus({ preventScroll: true })
        }}
        onCloseAutoFocus={event => { event.preventDefault(); restoreFocus(previousFocus.current) }}
        onEscapeKeyDown={event => guardCoveredDialogEscape(event, content.current)}
      >
        <Dialog.Title className="sr-only">{title}</Dialog.Title>
        <div className="console-detail-controls">
          <Dialog.Close asChild><IconButton aria-label={t("Close machine details")}><X size={18} /></IconButton></Dialog.Close>
        </div>
        <div className="console-detail-body">{children}</div>
      </Dialog.Content>
    </Dialog.Portal>
  </Dialog.Root>
}
