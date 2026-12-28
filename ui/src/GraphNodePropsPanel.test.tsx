import { describe, expect, it } from 'vitest'
import { renderToStaticMarkup } from 'react-dom/server'
import { GraphNodePropsPanel, type GraphNodePropsPanelProps } from './GraphNodePropsPanel'

const node = {
  id: 'avoid',
  nodeType: 'http',
  label: '隐患规避',
  config: { Method: 'POST' },
  inputs: { Applicant: { From: '$input', Field: 'Applicant' } },
}
const endpoints = {
  inputs: [{ id: 'in', label: 'IN' }],
  outputs: [{ id: 'out', label: 'OUT' }],
}

function render(props: Partial<GraphNodePropsPanelProps> = {}) {
  return renderToStaticMarkup(
    <GraphNodePropsPanel
      node={node}
      spec={{ ID: 'http', Name: 'HTTP 请求', Endpoints: {} }}
      onChange={() => {}}
      endpoints={endpoints}
      endpointSides={{}}
      onEndpointSidesChange={() => {}}
      {...props}
    />,
  )
}

describe('GraphNodePropsPanel', () => {
  it('顶部按节点说明、节点 ID、名称排列，只有一层页签', () => {
    const html = render()
    expect(html.indexOf('HTTP 请求')).toBeLessThan(html.indexOf('节点 ID: avoid'))
    expect(html.indexOf('节点 ID: avoid')).toBeLessThan(html.indexOf('名称'))
    expect(html.match(/role="tablist"/g)).toHaveLength(1)
    expect(html).toContain('配置')
    expect(html).toContain('端点方位')
    expect(html).toContain('配置与输入绑定')
    // 名称与输入框同一行
    expect(html).toMatch(/<label class="[^"]*items-center[^"]*"><span[^>]*>名称<\/span><input/)
  })

  it('readOnly 禁用编辑控件，保留关闭入口且不显示删除节点', () => {
    const html = render({ readOnly: true, onClose: () => {}, onDelete: () => {} })
    expect(html).toContain('<fieldset disabled=""')
    expect(html).toMatch(/名称<\/span><input[^>]*disabled/)
    expect(html).not.toContain('删除节点')
    expect(html).toContain('aria-label="关闭"')
  })
})
