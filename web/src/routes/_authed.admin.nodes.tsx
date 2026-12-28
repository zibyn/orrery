import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { createFileRoute, Link } from '@tanstack/react-router'
import { Server, Trash } from 'lucide-react'

import { api, listAll, type Node } from '@/api'
import { NodeCapacity } from '@/components/node-capacity'
import { NodePauseResumeButton } from '@/components/node-pause-resume-button'
import { ConfirmDialog } from '@/components/confirm-dialog'
import { ListPager, pageSearch, usePagedList } from '@/components/list-pager'
import { PageBreadcrumb, PageHeader } from '@/components/page-header'
import { EmptyState, LoadingRow } from '@/components/page-parts'
import { StatusBadge } from '@/components/status-badge'
import { AlertDialogTrigger } from '@/components/ui/alert-dialog'
import { Button } from '@/components/ui/button'
import {
  Item,
  ItemActions,
  ItemContent,
  ItemDescription,
  ItemGroup,
  ItemMedia,
  ItemTitle,
} from '@/components/ui/item'
import { formatSince, mergeNodeCapacity, nodeListPollInterval } from '@/lib/nodes'
import { useLocale } from '@/lib/i18n'
import { countLabel, NODE_STATUS_REASONS } from '@/lib/labels'
import { capacityQuery } from '@/lib/queries'
import { formatTimestamp } from '@/lib/tokens'
import { m } from '@/paraglide/messages'
import { getLocale } from '@/paraglide/runtime'

export const Route = createFileRoute('/_authed/admin/nodes')({
  validateSearch: pageSearch,
  component: NodesPage,
})

function NodesPage() {
  useLocale() // re-render on a language switch (see lib/i18n.tsx)
  const queryClient = useQueryClient()

  const nodes = useQuery({
    queryKey: ['nodes'],
    queryFn: () => listAll<Node>('/nodes'),
    refetchInterval: (query) => nodeListPollInterval(query.state.data),
  })
  const capacity = useQuery({
    ...capacityQuery,
    // A live Node the Node list missed (registered between the two reads) still shows (mergeNodeCapacity), so its own rows count too.
    refetchInterval: (query) =>
      nodeListPollInterval([...(nodes.data ?? []), ...(query.state.data?.items ?? [])]),
  })

  const invalidate = () => {
    queryClient.invalidateQueries({ queryKey: ['nodes'] })
    queryClient.invalidateQueries({ queryKey: ['capacity'] })
  }
  const action = useMutation({
    mutationFn: ({ id, verb }: { id: string; verb: 'pause' | 'resume' }) =>
      api<Node>('POST', `/nodes/${id}/${verb}`),
    onSuccess: invalidate,
  })
  const remove = useMutation({
    mutationFn: (id: string) => api<Node>('DELETE', `/nodes/${id}`),
    onSuccess: invalidate,
  })

  const rows = mergeNodeCapacity(nodes.data ?? [], capacity.data?.items ?? [])
  // The server's problem detail explains why a pause/resume/delete was refused
  // (for example delete preconditions, or resuming a lost Node).

  const paged = usePagedList(rows)

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        above={
          <PageBreadcrumb
            trail={[{ label: m.nav_group_admin() }]}
            current={m.nodes_title()}
          />
        }
        title={m.nodes_title()}
        description={m.nodes_description()}
        meta={countLabel(rows.length || undefined, m.nodes_count_one, m.nodes_count_other)}
      />

      {(nodes.isPending || capacity.isPending) && <LoadingRow label={m.nodes_loading()} />}

      {nodes.data && rows.length === 0 && (
        <EmptyState
          className="border"
          icon={<Server />}
          title={m.nodes_empty_title()}
          description={m.nodes_empty_description()}
        />
      )}

      {rows.length > 0 && (
        <ItemGroup className="gap-2">
          {paged.items.map((row) => (
            <Item key={row.id} variant="outline" role="listitem" data-testid="node-row">
              <ItemMedia variant="icon">
                <Server />
              </ItemMedia>
              <ItemContent>
                <ItemTitle>
                  <Link to="/admin/nodes/$id" params={{ id: row.id }} className="hover:underline">
                    {row.name}
                  </Link>
                  <StatusBadge state={row.status} />
                  {row.status === 'unavailable' && row.statusReason && (
                    <span className="text-xs font-normal text-muted-foreground">
                      {NODE_STATUS_REASONS[row.statusReason]?.() ?? row.statusReason}
                    </span>
                  )}
                </ItemTitle>
                <ItemDescription>
                  <span className="font-mono" title={row.id}>
                    {row.id.slice(0, 8)}
                  </span>
                  {row.paused !== null && (
                    <>
                      {' · '}
                      <span title={formatTimestamp(row.lastSeenAt)}>
                        {m.nodes_last_seen({ time: formatSince(row.lastSeenAt, nodes.dataUpdatedAt, getLocale()) })}
                      </span>
                    </>
                  )}
                </ItemDescription>
                {row.status === 'outdated' && (
                  <p className="text-xs text-warning">{m.nodes_outdated()}</p>
                )}
                {row.unhealthyGPUs > 0 && (
                  <p className="text-xs text-destructive">
                    {row.unhealthyGPUs === 1
                      ? m.nodes_gpu_unhealthy_one({ count: row.unhealthyGPUs })
                      : m.nodes_gpu_unhealthy_other({ count: row.unhealthyGPUs })}
                  </p>
                )}
                <NodeCapacity gpus={row.gpus} cpu={row.cpu} memory={row.memory} disk={row.disk} />
              </ItemContent>
              <ItemActions>
                <NodePauseResumeButton
                  paused={row.paused}
                  size="sm"
                  resumeDisabled={action.isPending || remove.isPending || row.status === 'lost'}
                  pauseDisabled={action.isPending || remove.isPending || row.paused === null}
                  onAction={(verb) => action.mutate({ id: row.id, verb })}
                />
                <ConfirmDialog
                  trigger={
                    <AlertDialogTrigger
                      render={
                        <Button
                          variant="ghost"
                          size="sm"
                          disabled={action.isPending || remove.isPending}
                        />
                      }
                    >
                      <Trash data-icon="inline-start" />
                      {m.common_delete()}
                    </AlertDialogTrigger>
                  }
                  title={m.nodes_delete_confirm({ name: row.name })}
                  description={m.common_irreversible()}
                  confirmLabel={m.common_delete()}
                  onConfirm={() => remove.mutate(row.id)}
                />
              </ItemActions>
            </Item>
          ))}
        </ItemGroup>
      )}

      <ListPager {...paged} />
    </div>
  )
}

