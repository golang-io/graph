import { describe, expect, it } from 'vitest'
import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { GraphInputsFields, schemaFlyoutBox } from './GraphInputsFields'

/** 无 DOM 环境下用最小节点描述对话框套内层滚动区的宿主结构。 */
function node(partial: { closest?: (selector: string) => HTMLElement | null; parentElement: HTMLElement | null }): HTMLElement {
  return partial as unknown as HTMLElement
}

describe('声明模式行宽', () => {
  it('参数名输入可伸缩，铺满整行而不留右侧空白', () => {
    const html = renderToStaticMarkup(
      createElement(GraphInputsFields, {
        mode: 'declare',
        schema: { type: 'object', properties: { items: { type: 'string' } } },
        onReplace: () => {},
      }),
    )
    const nameInput = html.match(/<input[^>]*aria-label="参数名 1"[^>]*>/)?.[0] ?? ''
    expect(nameInput).toContain('flex-1')
    expect(nameInput).not.toContain('w-28')
  })
})

describe('schemaFlyoutBox', () => {
  it('uses the host dialog box instead of the inner wrapper', () => {
    const dialog = node({ parentElement: null })
    const inner = node({ parentElement: dialog })
    const root = node({
      parentElement: inner,
      closest: (selector) => (selector === '[role="dialog"]' ? dialog : null),
    })
    // 正确行为：定位参照必须是看得见的对话框外框，不能是内层滚动区。
    expect(schemaFlyoutBox(root)).toBe(dialog)
  })

  it('falls back to the bordered parent when the host has no dialog', () => {
    const panel = node({ parentElement: null })
    const root = node({
      parentElement: panel,
      closest: () => null,
    })
    expect(schemaFlyoutBox(root)).toBe(panel)
  })
})
