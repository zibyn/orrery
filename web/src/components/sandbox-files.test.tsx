import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it } from 'vitest'

import type { FileEntry } from '@/api'
import { m } from '@/paraglide/messages'

import { SandboxFiles } from './sandbox-files'

const items: FileEntry[] = [
  { path: 'data', name: 'data', type: 'dir', size: 0, mode: 0o755, mod_time: '2026-01-01T00:00:00Z' },
  { path: 'a.txt', name: 'a.txt', type: 'file', size: 3, mode: 0o644, mod_time: '2026-01-01T00:00:00Z' },
]

// Server rendering shows what the cached listing renders, without a DOM.
function render(source: string) {
  const client = new QueryClient()
  client.setQueryData(['files', source, ''], { items })
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <SandboxFiles source={source} />
    </QueryClientProvider>,
  )
}

describe('SandboxFiles', () => {
  it('uploads a file and has no Resource publish action for a Sandbox', () => {
    const html = render('/sandboxes/sb-1')
    expect(html).toContain('type="file"')
    expect(html).toContain(m.files_upload())
    expect(html).not.toContain(m.files_upload_dir())
    expect(html).not.toContain('webkitdirectory')
  })

  it('uploads files and directories into a Volume without publishing a Resource', () => {
    const html = render('/volumes/v-1')
    expect(html).toContain('/api/v1/volumes/v-1/files/content?path=a.txt')
    expect(html).toContain('/api/v1/volumes/v-1/files/archive?path=data')
    expect(html).toContain('type="file"')
    expect(html).toContain(m.files_upload())
    // Directory upload is a Volume-only control.
    expect(html).toContain('webkitdirectory')
    expect(html).toContain(m.files_upload_dir())
  })
})
