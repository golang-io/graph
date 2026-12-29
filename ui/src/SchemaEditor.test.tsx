import { describe, expect, it } from 'vitest'
import { renderToStaticMarkup } from 'react-dom/server'
import { SchemaEditor } from './SchemaEditor'

const arraySchema = { type: 'array', items: { type: 'string' } } as const

function render(props: Partial<Parameters<typeof SchemaEditor>[0]> = {}) {
  return renderToStaticMarkup(<SchemaEditor schema={arraySchema} onChange={() => {}} {...props} />)
}

describe('SchemaEditor', () => {
  it('顶层类型由声明行给出时不再重复，仍保留 items 的类型选择', () => {
    const html = render({ showType: false })
    expect(html.match(/aria-label="类型"/g) ?? []).toHaveLength(1)
    expect(html).toContain('元素类型 items')
    expect(html).toContain('说明（可选）')
  })

  it('默认渲染自身类型选择', () => {
    expect(render().match(/aria-label="类型"/g) ?? []).toHaveLength(2)
  })
})
