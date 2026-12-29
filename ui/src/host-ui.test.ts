import { describe, expect, it } from 'vitest'
import { selectPopupPosition } from './host-ui'

const viewport = { width: 900, height: 700 }
/** 8 个运行参数类型的下拉高度约 240px，比声明模式行列表的剩余空间更高。 */
const popup = { width: 140, height: 240 }

function rect(partial: { left: number; top: number; width: number; height: number }): DOMRect {
  return {
    ...partial,
    right: partial.left + partial.width,
    bottom: partial.top + partial.height,
  } as DOMRect
}

describe('selectPopupPosition', () => {
  it('下方空间不够且上方更宽裕时翻到上方，整份下拉不被裁切', () => {
    const trigger = rect({ left: 70, top: 520, width: 112, height: 32 })
    const pos = selectPopupPosition(trigger, popup, viewport)
    expect(pos.top + pos.maxHeight).toBeLessThanOrEqual(trigger.top)
    expect(pos.maxHeight).toBe(popup.height)
    expect(pos.minWidth).toBe(trigger.width)
  })

  it('默认贴在触发框下方，下拉完整可见', () => {
    const trigger = rect({ left: 70, top: 120, width: 112, height: 32 })
    const pos = selectPopupPosition(trigger, popup, viewport)
    expect(pos.top).toBeGreaterThanOrEqual(trigger.bottom)
    expect(pos.maxHeight).toBeGreaterThanOrEqual(popup.height)
  })

  it('左右夹取到视口内，宽度不小于触发框', () => {
    const trigger = rect({ left: 860, top: 120, width: 112, height: 32 })
    const pos = selectPopupPosition(trigger, popup, viewport)
    expect(pos.left).toBeGreaterThanOrEqual(8)
    expect(pos.left + Math.max(popup.width, trigger.width)).toBeLessThanOrEqual(viewport.width - 8)
  })
})
