import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { createFileRoute, Link, useNavigate } from '@tanstack/react-router'
import { Plus, Trash } from 'lucide-react'

import { api, type Volume } from '@/api'
import { ConfirmDialog } from '@/components/confirm-dialog'
import { PageBreadcrumb, PageHeader } from '@/components/page-header'
import { Detail, LoadingRow } from '@/components/page-parts'
import { SandboxFiles } from '@/components/sandbox-files'
import { StatusBadge } from '@/components/status-badge'
import { AlertDialogTrigger } from '@/components/ui/alert-dialog'
import { Button, buttonVariants } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import { formatBytes } from '@/lib/files'
import { useLocale } from '@/lib/i18n'
import { formatTimestamp } from '@/lib/tokens'
import { cn } from '@/lib/utils'
import { m } from '@/paraglide/messages'

export const Route = createFileRoute('/_authed/volumes/$id')({
  component: VolumeDetailPage,
})

function VolumeDetailPage() {
  useLocale() // re-render on a language switch (see lib/i18n.tsx)
  const { id } = Route.useParams()
  const navigate = useNavigate()
  const queryClient = useQueryClient()

  const volume = useQuery({
    queryKey: ['volume', id],
    queryFn: () => api<Volume>('GET', `/volumes/${id}`),
  })
  const remove = useMutation({
    mutationFn: () => api<Volume>('DELETE', `/volumes/${id}`),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ['volumes'] })
      void navigate({ to: '/volumes' })
    },
  })
  const current = volume.data
  const live = current?.state === 'ready'

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        above={
          <PageBreadcrumb
            trail={[{ label: m.nav_volumes(), to: '/volumes' }]}
            current={current?.name ?? id}
          />
        }
        title={current?.name ?? id}
        actions={
          current &&
          live && (
            <>
              <Link
                to="/sandboxes/new"
                search={{ volume: current.id }}
                className={cn(buttonVariants({ variant: 'outline' }))}
              >
                <Plus data-icon="inline-start" />
                {m.volume_new_sandbox()}
              </Link>
              <ConfirmDialog
                trigger={
                  <AlertDialogTrigger
                    render={
                      <Button
                        variant="outline"
                        disabled={remove.isPending || current.held_by !== null}
                        title={current.held_by ? m.volume_delete_held() : undefined}
                      />
                    }
                  >
                    <Trash data-icon="inline-start" />
                    {m.common_delete()}
                  </AlertDialogTrigger>
                }
                title={m.volume_delete_confirm({ name: current.name })}
                description={m.common_irreversible()}
                confirmLabel={m.common_delete()}
                onConfirm={() => remove.mutate()}
              />
            </>
          )
        }
      />

      {volume.isPending && <LoadingRow label={m.common_loading()} />}

      {current && (
        <Card>
          <CardContent>
            <dl className="grid gap-4 sm:grid-cols-2 lg:grid-cols-3">
              <Detail label={m.sandbox_state()}>
                <StatusBadge state={current.state} data-testid="volume-state" />
              </Detail>
              <Detail label={m.volume_mode()}>
                <span data-testid="volume-mode">
                  {current.mode === 'ro' ? m.volume_mode_ro() : m.volume_mode_rw()}
                </span>
              </Detail>
              <Detail label={m.volume_held_by()}>
                {current.held_by ? (
                  <Link
                    to="/sandboxes/$id"
                    params={{ id: current.held_by }}
                    className="font-mono text-xs hover:underline"
                    data-testid="volume-holder"
                  >
                    {current.held_by}
                  </Link>
                ) : (
                  '—'
                )}
              </Detail>
              <Detail label={m.volume_committed()}>
                {current.committed_at ? formatTimestamp(current.committed_at) : m.volume_never_committed()}
              </Detail>
              <Detail label={m.volume_size()}>{formatBytes(current.size)}</Detail>
              <Detail label={m.common_created_time()}>{formatTimestamp(current.created_at)}</Detail>
            </dl>
            {live && current.held_by && (
              <p className="mt-4 text-xs text-muted-foreground">{m.volume_delete_held()}</p>
            )}
          </CardContent>
        </Card>
      )}

      {current && live && (
        <div className="flex flex-col gap-2">
          <p className="text-sm text-muted-foreground" data-testid="volume-files-as-of">
            {current.pending_migration
              ? m.volume_pending_migration()
              : current.committed_at
                ? m.volume_files_as_of({ time: formatTimestamp(current.committed_at) })
                : m.volume_files_never()}
          </p>
          <SandboxFiles source={`/volumes/${id}`} baseGenerationId={current.head_generation_id} />
        </div>
      )}
    </div>
  )
}
