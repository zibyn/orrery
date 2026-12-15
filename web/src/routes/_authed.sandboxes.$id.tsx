import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { createFileRoute, Link, useNavigate } from '@tanstack/react-router'
import { Play, ScrollText, Square, Terminal, Trash } from 'lucide-react'
import { type ReactNode, useState } from 'react'

import {
  api,
  type CapacityNode,
  listAll,
  type ListResponse,
  type Sandbox,
  type SandboxUsage,
  type Template,
} from '@/api'
import { PageHeader } from '@/components/page-header'
import { SandboxFiles } from '@/components/sandbox-files'
import { SandboxPorts } from '@/components/sandbox-ports'
import { StatusBadge } from '@/components/status-badge'
import { Badge } from '@/components/ui/badge'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  AlertDialogTrigger,
} from '@/components/ui/alert-dialog'
import {
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbLink,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
} from '@/components/ui/breadcrumb'
import { Button, buttonVariants } from '@/components/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@/components/ui/card'
import { Spinner } from '@/components/ui/spinner'
import { formatBytes } from '@/lib/files'
import { useLocale } from '@/lib/i18n'
import {
  causeLabel,
  idleStopLabel,
  conditionLabel,
  reasonAction,
  reasonLabel,
  runtimeLabel,
  sandboxDiskLabel,
  stageLabel,
} from '@/lib/labels'
import { sandboxPollInterval } from '@/lib/sandbox'
import { templateForRef } from '@/lib/templates'
import { formatTimestamp } from '@/lib/tokens'
import { cn } from '@/lib/utils'
import { m } from '@/paraglide/messages'

export const Route = createFileRoute('/_authed/sandboxes/$id')({
  component: SandboxDetailPage,
})

function Detail({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex min-w-0 flex-col gap-0.5">
      <dt className="text-xs text-muted-foreground">{label}</dt>
      <dd className="min-w-0 text-sm">{children}</dd>
    </div>
  )
}

function SandboxDetailPage() {
  const [confirmOpen, setConfirmOpen] = useState(false)
  useLocale() // re-render on a language switch (see lib/i18n.tsx)
  const { id } = Route.useParams()
  const navigate = useNavigate()
  const queryClient = useQueryClient()

  const sandbox = useQuery({
    queryKey: ['sandbox', id],
    queryFn: () => api<Sandbox>('GET', `/sandboxes/${id}`),
    refetchInterval: (query) => sandboxPollInterval(query.state.data?.state),
  })

  const current = sandbox.data

  const templates = useQuery({
    queryKey: ['templates'],
    queryFn: () => listAll<Template>('/templates'),
  })

  // Live usage only exists for the current Node and generation (api.md §3).
  const usage = useQuery({
    queryKey: ['sandbox-usage', id],
    queryFn: () => api<SandboxUsage>('GET', `/sandboxes/${id}/usage`),
    enabled: sandbox.isSuccess,
    refetchInterval: current?.state === 'ready' ? 2000 : false,
  })

  // Node free space is capacity, deliberately a different number from the
  // Sandbox's own used/quota pair.
  const capacity = useQuery({
    queryKey: ['capacity'],
    queryFn: () => api<ListResponse<CapacityNode>>('GET', '/capacity'),
    enabled: Boolean(current?.node_id),
  })
  const nodeDisk = capacity.data?.items.find((entry) => entry.node_id === current?.node_id)?.disk

  const action = useMutation({
    mutationFn: (verb: 'start' | 'stop') => api<Sandbox>('POST', `/sandboxes/${id}/${verb}`),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['sandbox', id] })
      queryClient.invalidateQueries({ queryKey: ['sandboxes'] })
    },
  })
  const remove = useMutation({
    mutationFn: () => api<Sandbox>('DELETE', `/sandboxes/${id}`),
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ['sandboxes'] })
      navigate({ to: '/sandboxes' })
    },
  })

  const busy = current?.state === 'stopping' || current?.state === 'deleting' || current?.state === 'deleted'

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        above={
          <Breadcrumb aria-label={m.common_breadcrumb()}>
            <BreadcrumbList>
              <BreadcrumbItem>
                <BreadcrumbLink render={<Link to="/sandboxes" />}>{m.nav_sandboxes()}</BreadcrumbLink>
              </BreadcrumbItem>
              <BreadcrumbSeparator />
              <BreadcrumbItem>
                <BreadcrumbPage>{current?.name ?? id}</BreadcrumbPage>
              </BreadcrumbItem>
            </BreadcrumbList>
          </Breadcrumb>
        }
        title={current?.name ?? id}
        meta={
          current ? (
            <>
              <StatusBadge state={current.state} data-testid="sandbox-state" />
              <span>{runtimeLabel(current.runtime)}</span>
              <span aria-hidden="true">·</span>
              <span>
                {m.common_created({ time: formatTimestamp(current.created_at) })}
              </span>
            </>
          ) : undefined
        }
        actions={
          current ? (
            <>
              <Link
                to="/sandboxes/$id/execs"
                params={{ id }}
                className={cn(buttonVariants({ variant: 'outline' }))}
              >
                <ScrollText data-icon="inline-start" />
                {m.sandbox_execs()}
              </Link>
              {current.state === 'ready' ? (
                <Link
                  to="/sandboxes/$id/terminal"
                  params={{ id }}
                  className={cn(buttonVariants({ variant: 'outline' }))}
                >
                  <Terminal data-icon="inline-start" />
                  {m.sandbox_terminal()}
                </Link>
              ) : (
                <Button variant="outline" disabled title={m.sandbox_terminal_not_ready()}>
                  <Terminal data-icon="inline-start" />
                  {m.sandbox_terminal()}
                </Button>
              )}
              {current.state === 'stopped' ? (
                <Button
                  variant="outline"
                  disabled={action.isPending || remove.isPending}
                  onClick={() => action.mutate('start')}
                >
                  <Play data-icon="inline-start" />
                  {m.sandbox_start()}
                </Button>
              ) : (
                <Button
                  variant="outline"
                  disabled={busy || action.isPending || remove.isPending}
                  onClick={() => action.mutate('stop')}
                >
                  <Square data-icon="inline-start" />
                  {m.sandbox_stop()}
                </Button>
              )}
              <AlertDialog open={confirmOpen} onOpenChange={setConfirmOpen}>
                <AlertDialogTrigger
                  render={<Button variant="destructive" disabled={busy || remove.isPending} />}
                >
                  <Trash data-icon="inline-start" />
                  {m.sandbox_delete()}
                </AlertDialogTrigger>
                <AlertDialogContent>
                  <AlertDialogHeader>
                    <AlertDialogTitle>{m.sandbox_delete_title({ name: current.name })}</AlertDialogTitle>
                    <AlertDialogDescription>{m.sandbox_delete_description()}</AlertDialogDescription>
                  </AlertDialogHeader>
                  <AlertDialogFooter>
                    <AlertDialogCancel>{m.common_cancel()}</AlertDialogCancel>
                    <AlertDialogAction
                      variant="destructive"
                      data-testid="confirm-action"
                      onClick={() => {
                        setConfirmOpen(false)
                        remove.mutate()
                      }}
                    >
                      {m.common_delete()}
                    </AlertDialogAction>
                  </AlertDialogFooter>
                </AlertDialogContent>
              </AlertDialog>
            </>
          ) : undefined
        }
      />

      {sandbox.isPending && (
        <div className="flex items-center gap-2 py-8 text-sm text-muted-foreground">
          <Spinner />
          {m.sandbox_loading()}
        </div>
      )}

      {current && (
        <Card>
          <CardHeader>
            <CardTitle>{m.sandbox_details()}</CardTitle>
          </CardHeader>
          <CardContent>
            <dl className="grid grid-cols-2 gap-x-6 gap-y-4 sm:grid-cols-3 lg:grid-cols-4">
              {current.cause && (
                <Detail label={m.sandbox_cause()}>{causeLabel(current.cause)}</Detail>
              )}
              {current.stage && (
                <Detail label={m.diagnostic_stage()}>{stageLabel(current.stage)}</Detail>
              )}
              {current.reason && (
                <Detail label={m.diagnostic_reason()}>{reasonLabel(current.reason)}</Detail>
              )}
              {current.reason && reasonAction(current.reason) && (
                <Detail label={m.diagnostic_next_step()}>{reasonAction(current.reason)}</Detail>
              )}
              {current.queue_position != null && (
                <Detail label={m.sandbox_queue_position()}>{current.queue_position}</Detail>
              )}
              {current.blocked_reason && (
                <Detail label={m.sandbox_blocked_reason()}>{current.blocked_reason}</Detail>
              )}
              {current.conditions.length > 0 && (
                <Detail label={m.sandbox_conditions()}>
                  {current.conditions.map(conditionLabel).join('; ')}
                </Detail>
              )}
              <Detail label="CPU">{current.cpu}</Detail>
              <Detail label={m.sandbox_memory()}>
                {(current.memory / 1024 / 1024).toFixed(0)} MiB
              </Detail>
              <Detail label={m.sandbox_disk()}>
                <span data-testid="sandbox-disk">{sandboxDiskLabel(current.disk)}</span>
              </Detail>
              <Detail label="GPU">
                {current.gpu
                  ? `${current.gpu.count}${current.gpu.model ? ` × ${current.gpu.model}` : ''}`
                  : '—'}
              </Detail>
              <Detail label={m.sandbox_idle_stop()}>{idleStopLabel(current.idle_stop)}</Detail>
              <Detail label={m.label_volumes()}>
                {current.volumes?.length ? (
                  <div className="flex flex-col gap-0.5" data-testid="sandbox-volumes">
                    {current.volumes.map((mount) => (
                      <Link
                        key={mount.path}
                        to="/volumes/$id"
                        params={{ id: mount.volume }}
                        className="hover:underline"
                      >
                        <span className="font-mono text-xs">{mount.path}</span> ←{' '}
                        <span className="font-mono text-xs">{mount.volume.slice(0, 8)}</span>
                        {' · '}
                        {mount.mode === 'ro' ? m.volume_mode_ro() : m.volume_mode_rw()}
                      </Link>
                    ))}
                  </div>
                ) : (
                  '—'
                )}
              </Detail>
              {current.node_id && (
                <Detail label={m.sandbox_node()}>
                  <span className="font-mono text-xs" title={current.node_id}>
                    {current.node_id.slice(0, 8)}
                  </span>
                </Detail>
              )}
              <TemplateDetail refName={current.template} templates={templates.data ?? []} />
            </dl>
          </CardContent>
        </Card>
      )}

      {current && (
        <UsageCard
          sandbox={current}
          usage={usage.data}
          loading={usage.isPending}
          nodeDisk={nodeDisk}
        />
      )}

      {current && current.state !== 'ready' && !busy && (
        <p className="text-sm text-muted-foreground">
          {current.state === 'stopped' ? m.sandbox_stopped_hint() : m.sandbox_ready_hint()}
        </p>
      )}

      {current?.state === 'ready' && (
        <div className="grid gap-4 lg:grid-cols-2">
          <SandboxFiles source={`/sandboxes/${id}`} />
          <SandboxPorts sandboxId={id} />
        </div>
      )}
    </div>
  )
}

function freshnessLabel(freshness: SandboxUsage['freshness']): string {
  if (freshness === 'fresh') return m.usage_fresh()
  if (freshness === 'stale') return m.usage_stale()
  return m.usage_unavailable()
}

// UsageCard separates the Sandbox's own used/quota pair from the Node's free
// space. A null measurement is shown as unavailable, never as zero.
function UsageCard({
  sandbox,
  usage,
  loading,
  nodeDisk,
}: {
  sandbox: Sandbox
  usage: SandboxUsage | undefined
  loading: boolean
  nodeDisk: CapacityNode['disk'] | undefined
}) {
  // Defensive: an older Server may send null for an empty list.
  const unavailable = (name: string) =>
    usage?.unavailable?.includes(name) ? m.usage_unknown() : undefined
  const value = (shown: string | undefined) => shown ?? m.usage_unknown()
  return (
    <Card>
      <CardHeader>
        <CardTitle>{m.usage_title()}</CardTitle>
        <CardDescription>{m.usage_description()}</CardDescription>
      </CardHeader>
      <CardContent>
        {!usage ? (
          <div className="flex items-center gap-2 text-sm text-muted-foreground">
            {loading ? <Spinner /> : null}
            {m.usage_no_sample()}
          </div>
        ) : (
          <>
            <div className="flex flex-wrap items-center gap-2 text-sm">
              <span className="text-muted-foreground">{m.usage_freshness()}</span>
              <Badge
                variant={
                  usage.freshness === 'fresh'
                    ? 'success'
                    : usage.freshness === 'stale'
                      ? 'warning'
                      : 'secondary'
                }
                data-testid="usage-freshness"
              >
                {freshnessLabel(usage.freshness)}
              </Badge>
              <span className="text-muted-foreground">
                {usage.sampled_at
                  ? m.usage_sampled_at({ time: formatTimestamp(usage.sampled_at) })
                  : m.usage_no_sample()}
              </span>
            </div>
            {(usage.freshness === 'stale' || usage.freshness === 'unavailable') && (
              <p className="mt-2 text-sm text-muted-foreground" data-testid="usage-freshness-hint">
                {usage.freshness === 'stale' ? m.usage_stale_hint() : m.usage_unavailable_hint()}
              </p>
            )}

            <dl className="mt-4 grid grid-cols-2 gap-x-6 gap-y-4 sm:grid-cols-3">
              <Detail label={m.usage_cpu()}>
                <span data-testid="usage-cpu">
                  {usage.cpu_cores == null
                    ? value(unavailable('cpu'))
                    : m.usage_cores({ value: usage.cpu_cores.toFixed(2) })}
                </span>
              </Detail>
              <Detail label={m.usage_memory()}>
                <span data-testid="usage-memory">
                  {usage.memory_bytes == null
                    ? value(unavailable('memory'))
                    : usage.memory_limit_bytes == null
                      ? formatBytes(usage.memory_bytes)
                      : m.usage_memory_with_limit({
                          used: formatBytes(usage.memory_bytes),
                          limit: formatBytes(usage.memory_limit_bytes),
                        })}
                </span>
              </Detail>
              <Detail label={m.usage_gpu()}>
                <span data-testid="usage-gpus">
                  {(usage.gpus ?? []).length === 0
                    ? sandbox.gpu
                      ? value(unavailable('gpu') ?? m.usage_gpu_missing())
                      : '—'
                    : usage.gpus
                        .map((gpu) => {
                          const utilization =
                            gpu.utilization_percent == null
                              ? m.usage_unknown()
                              : m.usage_gpu_utilization({
                                  percent: String(gpu.utilization_percent),
                                })
                          const memory =
                            gpu.memory_used_bytes == null || gpu.memory_total_bytes == null
                              ? m.usage_unknown()
                              : m.usage_gpu_memory({
                                  used: formatBytes(gpu.memory_used_bytes),
                                  total: formatBytes(gpu.memory_total_bytes),
                                })
                          return `${gpu.uuid.slice(0, 8)}: ${utilization} · ${memory}`
                        })
                        .join('; ')}
                </span>
              </Detail>
              <Detail label={m.usage_disk_used()}>
                <span data-testid="usage-disk-used">
                  {usage.disk_bytes == null
                    ? value(unavailable('disk'))
                    : formatBytes(usage.disk_bytes)}
                </span>
              </Detail>
              <Detail label={m.usage_disk_quota()}>
                <span data-testid="usage-disk-quota">{sandboxDiskLabel(sandbox.disk)}</span>
              </Detail>
              <Detail label={m.usage_node_free()}>
                <span data-testid="usage-node-free">
                  {nodeDisk ? formatBytes(nodeDisk.free) : m.usage_unknown()}
                </span>
              </Detail>
            </dl>
          </>
        )}
      </CardContent>
    </Card>
  )
}

function TemplateDetail({ refName, templates }: { refName: string; templates: Template[] }) {
  const { template, label, digest } = templateForRef(refName, templates)
  return (
    <Detail label={m.label_template()}>
      <span title={refName}>
        {template ? (
          <Link to="/templates/$id" params={{ id: template.id }} className="hover:underline">
            {label}
          </Link>
        ) : (
          <span className="break-all">{label}</span>
        )}
        {digest && (
          <span className="ml-1.5 font-mono text-xs text-muted-foreground">
            {digest.slice(0, 19)}
          </span>
        )}
      </span>
    </Detail>
  )
}
