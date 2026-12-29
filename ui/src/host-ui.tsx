import {
  forwardRef,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type ButtonHTMLAttributes,
  type ComponentProps,
  type HTMLAttributes,
  type ReactNode,
} from 'react'
import { createPortal } from 'react-dom'
import { Check, ChevronDown } from 'lucide-react'
import { cn } from './cn'

type ButtonVariant = 'default' | 'destructive' | 'outline' | 'secondary' | 'ghost' | 'link'
type ButtonSize = 'default' | 'sm' | 'lg' | 'icon'

const buttonVariantClass: Record<ButtonVariant, string> = {
  default: 'bg-primary text-primary-foreground hover:bg-primary/90',
  destructive: 'bg-destructive text-destructive-foreground hover:opacity-90',
  outline: 'border border-border bg-transparent hover:bg-primary/8',
  secondary: 'bg-secondary text-foreground hover:bg-primary/8',
  ghost: 'hover:bg-primary/8',
  link: 'text-primary underline-offset-4 hover:underline',
}

const buttonSizeClass: Record<ButtonSize, string> = {
  default: 'h-[var(--control-height)] px-3.5 py-0',
  sm: 'h-[var(--control-height-sm)] px-2.5 text-xs',
  lg: 'h-[var(--control-height-lg)] px-[18px]',
  icon: 'h-[var(--control-height)] w-[var(--control-height)]',
}

export function Button({
  variant = 'default',
  size = 'default',
  className,
  type = 'button',
  ...props
}: ButtonHTMLAttributes<HTMLButtonElement> & { variant?: ButtonVariant; size?: ButtonSize }) {
  return (
    <button
      type={type}
      className={cn(
        'inline-flex items-center justify-center gap-2 whitespace-nowrap rounded-ui text-sm font-semibold transition-colors disabled:pointer-events-none disabled:opacity-50 [&_svg]:pointer-events-none [&_svg]:size-4 [&_svg]:shrink-0',
        buttonVariantClass[variant],
        buttonSizeClass[size],
        className,
      )}
      {...props}
    />
  )
}

export const Input = forwardRef<HTMLInputElement, ComponentProps<'input'>>(
  ({ className, ...props }, ref) => (
    <input
      ref={ref}
      className={cn(
        'flex h-[var(--control-height)] w-full rounded-ui border border-input bg-background px-3 py-1 text-sm text-foreground',
        className,
      )}
      {...props}
    />
  ),
)
Input.displayName = 'Input'

export const Textarea = forwardRef<HTMLTextAreaElement, ComponentProps<'textarea'>>(
  ({ className, ...props }, ref) => (
    <textarea
      ref={ref}
      className={cn(
        'flex min-h-16 w-full rounded-ui border border-input bg-background px-3 py-2 text-sm text-foreground',
        className,
      )}
      {...props}
    />
  ),
)
Textarea.displayName = 'Textarea'

export function ScrollArea({
  className,
  children,
  viewportProps,
}: {
  className?: string
  children?: ReactNode
  viewportProps?: HTMLAttributes<HTMLDivElement>
}) {
  return (
    <div className={cn('overflow-auto', className)} {...viewportProps}>
      {children}
    </div>
  )
}

export type SelectOption = {
  value: string
  label: ReactNode
  disabled?: boolean
}

export type SelectProps = {
  value: string
  onChange: (value: string) => void
  options: readonly SelectOption[]
  placeholder?: string
  disabled?: boolean
  className?: string
  buttonClassName?: string
  contentClassName?: string
  'aria-label'?: string
}

type SelectPopupPosition = { left: number; top: number; maxHeight: number; minWidth: number }

/** 下拉挂到 body 后按触发框定位：下方空间不足且上方更宽裕时翻转，避免被宿主滚动区裁切。 */
export function selectPopupPosition(
  trigger: DOMRect,
  popup: { width: number; height: number },
  viewport: { width: number; height: number } = { width: window.innerWidth, height: window.innerHeight },
): SelectPopupPosition {
  const gap = 4
  const margin = 8
  const width = Math.max(popup.width, trigger.width)
  const below = Math.max(0, viewport.height - trigger.bottom - gap - margin)
  const above = Math.max(0, trigger.top - gap - margin)
  const flip = popup.height > below && above > below
  const maxHeight = Math.min(popup.height, flip ? above : below)
  return {
    left: Math.min(Math.max(margin, trigger.left), Math.max(margin, viewport.width - width - margin)),
    top: flip ? Math.max(margin, trigger.top - gap - maxHeight) : trigger.bottom + gap,
    maxHeight,
    minWidth: trigger.width,
  }
}

export function Select({
  value,
  onChange,
  options,
  placeholder,
  disabled = false,
  className,
  buttonClassName,
  contentClassName,
  'aria-label': ariaLabel,
}: SelectProps) {
  const [open, setOpen] = useState(false)
  const [activeIndex, setActiveIndex] = useState(-1)
  const [pos, setPos] = useState<SelectPopupPosition | null>(null)
  const containerRef = useRef<HTMLDivElement>(null)
  const triggerRef = useRef<HTMLButtonElement>(null)
  const contentRef = useRef<HTMLDivElement>(null)

  const selectedIndex = options.findIndex((o) => o.value === value)
  const selected = options[selectedIndex]

  useLayoutEffect(() => {
    if (!open) return
    const measure = () => {
      const trigger = triggerRef.current?.getBoundingClientRect()
      const content = contentRef.current
      if (!trigger || !content) return
      // scrollHeight/Width 不受 maxHeight 约束，滚动重定位时不会抖动。
      const next = selectPopupPosition(trigger, { width: content.scrollWidth, height: content.scrollHeight })
      setPos((prev) =>
        prev && prev.left === next.left && prev.top === next.top && prev.maxHeight === next.maxHeight && prev.minWidth === next.minWidth
          ? prev
          : next,
      )
    }
    measure()
    // capture 覆盖所有祖先滚动区（如运行参数弹窗内的 overflow-y-auto）。
    window.addEventListener('scroll', measure, true)
    window.addEventListener('resize', measure)
    return () => {
      window.removeEventListener('scroll', measure, true)
      window.removeEventListener('resize', measure)
    }
  }, [open])

  useEffect(() => {
    if (!open) return
    setActiveIndex(selectedIndex >= 0 ? selectedIndex : 0)
    const onDown = (e: MouseEvent) => {
      const target = e.target as Node
      if (containerRef.current?.contains(target) || contentRef.current?.contains(target)) return
      setOpen(false)
    }
    window.addEventListener('mousedown', onDown)
    return () => {
      window.removeEventListener('mousedown', onDown)
    }
  }, [open, selectedIndex])

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (disabled) return

    if (!open) {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp' || e.key === 'Enter' || e.key === ' ') {
        e.preventDefault()
        setOpen(true)
      }
      return
    }

    if (e.key === 'Escape' || e.key === 'Tab') {
      setOpen(false)
      if (e.key === 'Escape') {
        e.preventDefault()
        triggerRef.current?.focus()
      }
      return
    }

    if (e.key === 'ArrowDown') {
      e.preventDefault()
      setActiveIndex((prev) => (prev + 1 < options.length ? prev + 1 : 0))
      return
    }

    if (e.key === 'ArrowUp') {
      e.preventDefault()
      setActiveIndex((prev) => (prev - 1 >= 0 ? prev - 1 : options.length - 1))
      return
    }

    if (e.key === 'Enter' || e.key === ' ') {
      e.preventDefault()
      const opt = options[activeIndex]
      if (opt && !opt.disabled) {
        onChange(opt.value)
        setOpen(false)
        triggerRef.current?.focus()
      }
    }
  }

  return (
    <div ref={containerRef} className={cn('relative inline-block text-left', className)}>
      <button
        ref={triggerRef}
        type="button"
        disabled={disabled}
        aria-haspopup="listbox"
        aria-expanded={open}
        aria-label={ariaLabel}
        onClick={() => !disabled && setOpen((prev) => !prev)}
        onKeyDown={handleKeyDown}
        className={cn(
          'inline-flex h-8 w-full items-center justify-between gap-1.5 rounded-ui border border-input bg-background px-2.5 py-1 text-xs text-foreground transition-colors hover:bg-primary/8 focus-visible:border-primary focus-visible:outline-none disabled:cursor-not-allowed disabled:opacity-50',
          buttonClassName,
        )}
      >
        <span className="truncate">{selected ? selected.label : (placeholder ?? '')}</span>
        <ChevronDown
          className={cn(
            'h-3.5 w-3.5 shrink-0 text-muted-foreground transition-transform duration-200',
            open && 'rotate-180',
          )}
        />
      </button>

      {open
        ? createPortal(
            <div
              ref={contentRef}
              role="listbox"
              tabIndex={-1}
              className={cn(
                'fixed z-80 w-max overflow-y-auto overscroll-contain rounded-ui border border-border bg-card p-1 text-foreground shadow-md animate-in fade-in-0 zoom-in-95',
                contentClassName,
              )}
              style={{
                left: pos?.left ?? 0,
                top: pos?.top ?? 0,
                minWidth: pos?.minWidth,
                maxHeight: pos?.maxHeight,
                visibility: pos ? undefined : 'hidden',
              }}
            >
              {options.map((option, idx) => {
                const isSelected = option.value === value
                const isHighlighted = idx === activeIndex
                return (
                  <button
                    key={option.value}
                    type="button"
                    role="option"
                    aria-selected={isSelected}
                    disabled={option.disabled}
                    onMouseEnter={() => setActiveIndex(idx)}
                    onClick={() => {
                      onChange(option.value)
                      setOpen(false)
                      triggerRef.current?.focus()
                    }}
                    className={cn(
                      'relative flex w-full cursor-pointer select-none items-center rounded-sm py-1.5 pl-7 pr-2 text-xs outline-none transition-colors text-foreground disabled:pointer-events-none disabled:opacity-50',
                      isHighlighted ? 'bg-primary/8' : 'hover:bg-primary/8',
                      isSelected && 'font-medium',
                    )}
                  >
                    {isSelected ? (
                      <span className="absolute left-1.5 flex h-3.5 w-3.5 shrink-0 items-center justify-center">
                        <Check className="h-3.5 w-3.5 text-primary" />
                      </span>
                    ) : null}
                    <span className="truncate">{option.label}</span>
                  </button>
                )
              })}
            </div>,
            document.body,
          )
        : null}
    </div>
  )
}

