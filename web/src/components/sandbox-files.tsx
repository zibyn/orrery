import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { ArrowUp, Download, File, Folder, Upload } from 'lucide-react'
import { useRef, useState } from 'react'

import {
  api,
  apiRaw,
  type FileEntry,
  type ManifestEntry,
  type VolumeCommit,
  type VolumeUpload,
} from '@/api'
import { ListPager, paginate } from '@/components/list-pager'
import { Button, buttonVariants } from '@/components/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Empty, EmptyDescription, EmptyHeader } from '@/components/ui/empty'
import {
  Item,
  ItemActions,
  ItemContent,
  ItemDescription,
  ItemGroup,
  ItemMedia,
  ItemTitle,
} from '@/components/ui/item'
import { Spinner } from '@/components/ui/spinner'
import {
  downloadHref,
  fileContentPath,
  filesPath,
  formatBytes,
  joinPath,
  parentPath,
} from '@/lib/files'
import { formatLocalDateTime } from '@/lib/tokens'
import { cn } from '@/lib/utils'
import { m } from '@/paraglide/messages'

type UploadSelection = { files: File[]; directory: boolean }

// Browses `source`'s files: `/sandboxes/{id}` (writable) or `/volumes/{id}`
// (its head Generation; uploading commits a new head through the Volume upload
// API). Both list and download the head (docs/spec/api.md §3, §8).
export function SandboxFiles({
  source,
  baseGenerationId = null,
}: {
  source: string
  baseGenerationId?: string | null
}) {
  const isVolume = source.startsWith('/volumes/')
  const [path, setPath] = useState('')
  // The page belongs to the directory it was picked in; opening another starts at 1.
  const [pageAt, setPageAt] = useState({ path, page: 1 })
  const queryClient = useQueryClient()
  const fileRef = useRef<HTMLInputElement>(null)
  const dirRef = useRef<HTMLInputElement>(null)

  const listing = useQuery({
    queryKey: ['files', source, path],
    queryFn: () => api<{ items: FileEntry[] }>('GET', filesPath(source, path)),
  })
  const paged = paginate(listing.data?.items ?? [], pageAt.path === path ? pageAt.page : 1)

  const upload = useMutation<VolumeCommit | void, Error, UploadSelection>({
    mutationFn: ({ files, directory }) =>
      isVolume
        ? uploadVolumeFiles(source, path, files, directory, baseGenerationId)
        : uploadSandboxFiles(source, path, files),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['files', source] })
      if (isVolume) queryClient.invalidateQueries({ queryKey: ['volume'] })
    },
  })

  return (
    <Card>
      <CardHeader className="flex-row items-start justify-between gap-3">
        <CardTitle>{m.files_title()}</CardTitle>
        <div className="flex gap-2">
          <input
            ref={fileRef}
            type="file"
            aria-label={m.files_upload_aria()}
            className="sr-only"
            disabled={upload.isPending}
            onChange={(event) => {
              const file = event.target.files?.[0]
              if (file) {
                upload.reset()
                upload.mutate({ files: [file], directory: false })
              }
              // Allow uploading the same name again.
              event.target.value = ''
            }}
          />
          <Button
            variant="outline"
            size="sm"
            disabled={upload.isPending}
            onClick={() => fileRef.current?.click()}
          >
            <Upload data-icon="inline-start" />
            {upload.isPending ? m.files_uploading() : m.files_upload()}
          </Button>
          {isVolume && (
            <>
              <input
                ref={dirRef}
                type="file"
                aria-label={m.files_upload_dir_aria()}
                className="sr-only"
                // Non-standard attribute React's types omit; spreading it
                // keeps the value in server-rendered markup too.
                {...({ webkitdirectory: '' } as Record<string, string>)}
                multiple
                disabled={upload.isPending}
                onChange={(event) => {
                  const files = Array.from(event.target.files ?? [])
                  if (files.length > 0) {
                    upload.reset()
                    upload.mutate({ files, directory: true })
                  }
                  // Allow uploading the same directory again.
                  event.target.value = ''
                }}
              />
              <Button
                variant="outline"
                size="sm"
                disabled={upload.isPending}
                onClick={() => dirRef.current?.click()}
              >
                <Upload data-icon="inline-start" />
                {m.files_upload_dir()}
              </Button>
            </>
          )}
        </div>
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        {upload.isError && (
          <p role="alert" className="text-sm text-destructive">
            {m.files_upload_failed({ message: upload.error.message })}
          </p>
        )}
        <div className="flex items-center gap-2">
          <Button
            variant="ghost"
            size="xs"
            disabled={!path}
            onClick={() => setPath(parentPath(path))}
          >
            <ArrowUp data-icon="inline-start" />
            {m.files_up()}
          </Button>
          <span className="truncate font-mono text-xs text-muted-foreground">/{path}</span>
        </div>

        {listing.isPending && (
          <div className="flex items-center gap-2 text-sm text-muted-foreground">
            <Spinner />
            {m.common_loading()}
          </div>
        )}

        {listing.data?.items.length === 0 && (
          <Empty className="border py-6">
            <EmptyHeader>
              <EmptyDescription>{m.files_empty()}</EmptyDescription>
            </EmptyHeader>
          </Empty>
        )}
        {listing.data && listing.data.items.length > 0 && (
          <ItemGroup className="gap-1">
            {paged.items.map((entry) => {
              const entryPath = entry.path || joinPath(path, entry.name)
              // Only files have a content download; directories are archived,
              // and the API rejects content requests for symlinks/other types.
              const href =
                entry.type === 'file'
                  ? downloadHref('file', source, entryPath)
                  : entry.type === 'dir'
                    ? downloadHref('dir', source, entryPath)
                    : null
              return (
                <Item
                  key={entryPath}
                  role="listitem"
                  variant="outline"
                  size="sm"
                  data-testid={`file-${entry.name}`}
                >
                  <ItemMedia variant="icon" className="text-muted-foreground">
                    {entry.type === 'dir' ? <Folder /> : <File />}
                  </ItemMedia>
                  <ItemContent className="min-w-0">
                    <ItemTitle>
                      {entry.type === 'dir' ? (
                        <button
                          type="button"
                          className="truncate text-left hover:underline"
                          onClick={() => setPath(entryPath)}
                        >
                          {entry.name}/
                        </button>
                      ) : (
                        <span className="truncate">{entry.name}</span>
                      )}
                    </ItemTitle>
                    <ItemDescription className="text-xs">
                      {entry.type === 'dir' ? m.files_directory() : formatBytes(entry.size)} ·{' '}
                      {formatLocalDateTime(entry.mod_time)}
                    </ItemDescription>
                  </ItemContent>
                  <ItemActions>
                    {href && (
                      <a
                        href={href}
                        download={entry.name}
                        className={cn(buttonVariants({ variant: 'ghost', size: 'xs' }))}
                      >
                        <Download data-icon="inline-start" />
                        {m.files_download()}
                      </a>
                    )}
                  </ItemActions>
                </Item>
              )
            })}
          </ItemGroup>
        )}
        <ListPager {...paged} onPageChange={(page) => setPageAt({ path, page })} />
      </CardContent>
    </Card>
  )
}

// Sandbox files are written straight through the node (api.md §5).
async function uploadSandboxFiles(source: string, dir: string, files: File[]): Promise<void> {
  for (const file of files) {
    await apiRaw('PUT', fileContentPath(source, joinPath(dir, file.name)), file)
  }
}

// Uploading into a Volume commits a new head Generation: the browser hashes
// the file (or each 4 MiB block), PUTs the missing objects to their presigned
// URLs and commits the session (docs/spec/api.md §3 "Volume"). A directory
// upload is one session listing every file under its relative path.
const volumeBlockSize = 4 * 1024 * 1024

async function sha256Hex(data: ArrayBuffer): Promise<string> {
  const digest = await crypto.subtle.digest('SHA-256', data)
  return Array.from(new Uint8Array(digest))
    .map((byte) => byte.toString(16).padStart(2, '0'))
    .join('')
}

function checksumBase64(digest: string): string {
  const bytes = digest.match(/.{2}/g) ?? []
  return btoa(String.fromCharCode(...bytes.map((pair) => parseInt(pair, 16))))
}

async function uploadVolumeFiles(
  source: string,
  dir: string,
  files: File[],
  directory: boolean,
  baseGenerationId: string | null,
): Promise<VolumeCommit> {
  const entries: ManifestEntry[] = []
  const directories = new Set<string>()
  const contents = new Map<string, ArrayBuffer>()

  for (const file of files) {
    const relative = directory && file.webkitRelativePath ? file.webkitRelativePath : file.name
    const target = joinPath(dir, relative)
    const segments = target.split('/')
    segments.pop()
    let ancestor = ''
    for (const segment of segments) {
      ancestor = ancestor ? `${ancestor}/${segment}` : segment
      if (directories.has(ancestor)) continue
      directories.add(ancestor)
      entries.push({ path: ancestor, type: 'dir' })
    }
    if (file.size > volumeBlockSize) {
      const blocks: string[] = []
      for (let offset = 0; offset < file.size; offset += volumeBlockSize) {
        const bytes = await file
          .slice(offset, Math.min(file.size, offset + volumeBlockSize))
          .arrayBuffer()
        const digest = await sha256Hex(bytes)
        blocks.push(digest)
        contents.set(digest, bytes)
      }
      entries.push({ path: target, type: 'file', size: file.size, blocks })
    } else {
      const bytes = await file.arrayBuffer()
      const digest = await sha256Hex(bytes)
      contents.set(digest, bytes)
      entries.push({ path: target, type: 'file', size: file.size, sha256: digest })
    }
  }

  const upload = await api<VolumeUpload>('POST', `${source}/uploads`, {
    base_generation_id: baseGenerationId,
    entries,
  })
  for (const put of upload.puts) {
    const bytes = contents.get(put.sha256)
    if (!bytes) throw new Error(`the server asked for an unknown object ${put.sha256}`)
    const response = await fetch(put.url, {
      method: 'PUT',
      body: bytes,
      headers: { 'x-amz-checksum-sha256': checksumBase64(put.sha256) },
    })
    if (!response.ok) throw new Error(`upload failed: HTTP ${response.status}`)
  }
  return api<VolumeCommit>('POST', `${source}/uploads/${upload.upload_id}/commit`)
}
