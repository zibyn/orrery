import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { createFileRoute, Link, useNavigate } from '@tanstack/react-router'
import { Ban, Box, Copy, Layers, Pin, Plus, ScrollText, Trash } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'

import { api, listAll, type Template, type TemplateVersion } from '@/api'
import { BuildLog } from '@/components/build-log'
import { ListPager, pageSearch, usePagedList } from '@/components/list-pager'
import { PageHeader } from '@/components/page-header'
import { StatusBadge } from '@/components/status-badge'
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
import { Badge } from '@/components/ui/badge'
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
import { Empty, EmptyDescription, EmptyHeader, EmptyMedia, EmptyTitle } from '@/components/ui/empty'
import { Spinner } from '@/components/ui/spinner'
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from '@/components/ui/table'
import { useLocale } from '@/lib/i18n'
import { causeLabel, sourceLabel, stateLabel } from '@/lib/labels'
import {
  buildLogMode,
  isTemplateVersionTerminal,
  templateIsWritable,
  templateOwnerLabel,
  templateVersionsPollInterval,
  versionActions,
  type VersionAction,
  versionIsCurrent,
} from '@/lib/templates'
import { formatTimestamp } from '@/lib/tokens'
import { cn } from '@/lib/utils'
import { m } from '@/paraglide/messages'

export const Route = createFileRoute('/_authed/templates/$id')({
  validateSearch: (search: Record<string, unknown>): { version?: string; page?: number } => ({
    version: typeof search.version === 'string' ? search.version : undefined,
    ...pageSearch(search),
  }),
  component: TemplateDetailPage,
})

function TemplateDetailPage() {
  const [confirmOpen, setConfirmOpen] = useState(false)
  useLocale() // re-render on a language switch (see lib/i18n.tsx)
  const { id } = Route.useParams()
  const { user } = Route.useRouteContext()
  const { version: selectedId } = Route.useSearch()
  const navigate = useNavigate()
  const queryClient = useQueryClient()

  const versions = useQuery({
    queryKey: ['template-versions', id],
    queryFn: () => listAll<TemplateVersion>(`/templates/${id}/versions`),
    refetchInterval: (query) => templateVersionsPollInterval(query.state.data),
  })
  const listed = versions.data?.find((item) => item.id === selectedId)
  // A ?version= the list does not hold (it may have been created since) is read on its own.
  const unlisted = useQuery({
    queryKey: ['template-version', id, selectedId],
    queryFn: () => api<TemplateVersion>('GET', `/templates/${id}/versions/${selectedId}`),
    enabled: selectedId !== undefined && versions.isSuccess && !listed,
    retry: false,
    refetchInterval: (query) => templateVersionsPollInterval(query.state.data && [query.state.data]),
  })
  const selected = listed ?? unlisted.data
  const building = [...(versions.data ?? []), ...(selected ? [selected] : [])].some(
    (version) => !isTemplateVersionTerminal(version.state),
  )
  const template = useQuery({
    queryKey: ['template', id],
    queryFn: () => api<Template>('GET', `/templates/${id}`),
    // The current pointer moves when a build becomes ready.
    refetchInterval: building ? 2000 : false,
  })
  // The last poll can predate the ready build's pointer move, so read the
  // Template once more when the builds end.
  const wasBuilding = useRef(false)
  useEffect(() => {
    if (wasBuilding.current && !building) {
      void queryClient.invalidateQueries({ queryKey: ['template', id] })
    }
    wasBuilding.current = building
  }, [building, id, queryClient])

  const current = template.data

  const remove = useMutation({
    mutationFn: () => api<Template>('DELETE', `/templates/${id}`),
    onSuccess: async () => {
      await queryClient.invalidateQueries({ queryKey: ['templates'] })
      void navigate({ to: '/templates' })
    },
  })
  const versionAction = useMutation({
    mutationFn: ({ verb, version }: { verb: VersionAction; version: string }) => {
      if (verb === 'cancel') return api('POST', `/templates/${id}/versions/${version}/cancel`)
      if (verb === 'setCurrent') return api('PUT', `/templates/${id}/current`, { version })
      return api('DELETE', `/templates/${id}/versions/${version}`)
    },
    onSuccess: () =>
      Promise.all([
        queryClient.invalidateQueries({ queryKey: ['template', id] }),
        queryClient.invalidateQueries({ queryKey: ['template-versions', id] }),
      ]),
  })
  const logMode = selected ? buildLogMode(selected) : 'none'

  const paged = usePagedList(versions.data)

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        above={
          <Breadcrumb aria-label={m.common_breadcrumb()}>
            <BreadcrumbList>
              <BreadcrumbItem>
                <BreadcrumbLink render={<Link to="/templates" />}>{m.nav_templates()}</BreadcrumbLink>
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
              <span>{templateOwnerLabel(current, user.id)}</span>
              {current.default && (
                <Badge variant="secondary">{m.template_badge_default()}</Badge>
              )}
              {current.default_gpu && (
                <Badge variant="secondary">{m.template_badge_default_gpu()}</Badge>
              )}
              <span aria-hidden="true">·</span>
              <span>
                {m.templates_current_version()}{' '}
                {current.current_version_id ? (
                  <span className="font-mono">{current.current_version_id}</span>
                ) : (
                  m.template_no_current()
                )}
              </span>
            </>
          ) : undefined
        }
        actions={
          current && (
            <>
              {current.current_version_id && (
                <Link
                  to="/sandboxes/new"
                  search={{ template: current.name }}
                  className={cn(buttonVariants())}
                >
                  <Box data-icon="inline-start" />
                  {m.template_new_sandbox()}
                </Link>
              )}
              {templateIsWritable(current) && (
                <>
                  <Link
                    to="/templates/$id/versions/new"
                    params={{ id }}
                    search={{ from: current.current_version_id ?? undefined }}
                    className={cn(buttonVariants({ variant: 'outline' }))}
                  >
                    <Plus data-icon="inline-start" />
                    {m.template_new_version()}
                  </Link>
                  <AlertDialog open={confirmOpen} onOpenChange={setConfirmOpen}>
                    <AlertDialogTrigger
                      render={
                        <Button
                          variant="outline"
                          disabled={remove.isPending}
                          data-testid="template-delete"
                        />
                      }
                    >
                      <Trash data-icon="inline-start" />
                      {remove.isPending ? m.template_deleting() : m.common_delete()}
                    </AlertDialogTrigger>
                    <AlertDialogContent>
                      <AlertDialogHeader>
                        <AlertDialogTitle>
                          {m.template_delete_confirm({ name: current.name })}
                        </AlertDialogTitle>
                        <AlertDialogDescription>{m.common_irreversible()}</AlertDialogDescription>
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
              )}
            </>
          )
        }
      />

      {current?.description && (
        <p className="text-sm text-muted-foreground" data-testid="template-description">
          {current.description}
        </p>
      )}

      {template.isPending && (
        <div className="flex items-center gap-2 py-8 text-sm text-muted-foreground">
          <Spinner />
          {m.template_loading()}
        </div>
      )}

      <Card>
        <CardHeader>
          <CardTitle>{m.template_versions()}</CardTitle>
          <CardDescription>{m.template_versions_description()}</CardDescription>
        </CardHeader>
        <CardContent className="px-0 pb-0">
          {versions.isPending && (
            <div className="flex items-center gap-2 px-5 pb-4 text-sm text-muted-foreground">
              <Spinner />
              {m.template_versions_loading()}
            </div>
          )}
          {versions.data?.length === 0 && (
            <Empty>
              <EmptyHeader>
                <EmptyMedia variant="icon">
                  <Layers />
                </EmptyMedia>
                <EmptyTitle>{m.template_versions_empty_title()}</EmptyTitle>
                <EmptyDescription>{m.template_versions_empty_description()}</EmptyDescription>
              </EmptyHeader>
            </Empty>
          )}
          {versions.data && versions.data.length > 0 && (
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead className="pl-5">{m.template_version()}</TableHead>
                  <TableHead>{m.template_state()}</TableHead>
                  <TableHead>{m.template_source()}</TableHead>
                  <TableHead>{m.common_created_time()}</TableHead>
                  <TableHead className="text-right">{m.template_build_log()}</TableHead>
                  <TableHead className="pr-5 text-right">{m.template_version_actions()}</TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {paged.items.map((version) => (
                  <TableRow key={version.id} data-testid={`version-${version.id}`}>
                    <TableCell className="pl-5">
                      <div className="flex items-center gap-2">
                        <span className="font-mono text-xs">{version.id}</span>
                        {versionIsCurrent(current, version.id) && (
                          <Badge
                            variant="secondary"
                            data-testid={`version-current-${version.id}`}
                          >
                            {m.common_current()}
                          </Badge>
                        )}
                      </div>
                    </TableCell>
                    <TableCell>
                      <StatusBadge
                        state={version.state}
                        data-testid={`version-state-${version.id}`}
                      />
                    </TableCell>
                    <TableCell className="text-xs text-muted-foreground">
                      {sourceLabel(version.source)}
                      {version.cause ? ` · ${causeLabel(version.cause)}` : ''}
                    </TableCell>
                    <TableCell className="text-xs whitespace-nowrap text-muted-foreground">
                      {formatTimestamp(version.created_at)}
                    </TableCell>
                    <TableCell className="text-right">
                      {version.build_exec_id ? (
                        <Link
                          to="/templates/$id"
                          params={{ id }}
                          search={(prev) => ({ ...prev, version: version.id })}
                          data-testid={`build-log-link-${version.id}`}
                          className={cn(buttonVariants({ variant: 'outline', size: 'sm' }))}
                        >
                          <ScrollText data-icon="inline-start" />
                          {m.template_build_log()}
                        </Link>
                      ) : (
                        <span className="text-xs text-muted-foreground">—</span>
                      )}
                    </TableCell>
                    <TableCell className="pr-5 text-right">
                      <VersionActions
                        actions={versionActions(current, version)}
                        templateId={id}
                        versionId={version.id}
                        newFrom={templateIsWritable(current) && version.request !== undefined}
                        disabled={versionAction.isPending}
                        onAction={(verb) => versionAction.mutate({ verb, version: version.id })}
                      />
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
          <ListPager {...paged} className="border-t px-5 py-3" />
        </CardContent>
      </Card>

      {selectedId && !selected && unlisted.isError && (
        <p className="text-sm text-muted-foreground">{m.template_not_in_list()}</p>
      )}

      {selected && (
        <Card>
          <CardHeader>
            <CardTitle>{m.template_build_log()}</CardTitle>
            <CardDescription>
              {selected.cause
                ? m.template_build_log_meta_cause({
                    source: sourceLabel(selected.source),
                    state: stateLabel(selected.state),
                    cause: causeLabel(selected.cause),
                  })
                : m.template_build_log_meta({
                    source: sourceLabel(selected.source),
                    state: stateLabel(selected.state),
                  })}
            </CardDescription>
          </CardHeader>
          <CardContent>
            {logMode !== 'none' && selected.build_exec_id ? (
              <BuildLog key={selected.build_exec_id} execId={selected.build_exec_id} mode={logMode} />
            ) : (
              <p className="text-sm text-muted-foreground">{m.template_no_build_log()}</p>
            )}
          </CardContent>
        </Card>
      )}
    </div>
  )
}

function VersionActions({
  actions,
  templateId,
  versionId,
  newFrom,
  disabled,
  onAction,
}: {
  actions: ReturnType<typeof versionActions>
  templateId: string
  versionId: string
  // The version kept its request, so a new version can start from it.
  newFrom: boolean
  disabled: boolean
  onAction: (verb: VersionAction) => void
}) {
  const [confirmOpen, setConfirmOpen] = useState(false)
  return (
    <div className="flex justify-end gap-2">
      {newFrom && (
        <Link
          to="/templates/$id/versions/new"
          params={{ id: templateId }}
          search={{ from: versionId }}
          data-testid={`version-new-from-${versionId}`}
          className={cn(buttonVariants({ variant: 'outline', size: 'sm' }))}
        >
          <Copy data-icon="inline-start" />
          {m.template_version_new_from()}
        </Link>
      )}
      {actions.cancel && (
        <Button
          variant="outline"
          size="sm"
          disabled={disabled}
          data-testid={`version-cancel-${versionId}`}
          onClick={() => onAction('cancel')}
        >
          <Ban data-icon="inline-start" />
          {m.common_cancel()}
        </Button>
      )}
      {actions.setCurrent && (
        <Button
          variant="outline"
          size="sm"
          disabled={disabled}
          data-testid={`version-set-current-${versionId}`}
          onClick={() => onAction('setCurrent')}
        >
          <Pin data-icon="inline-start" />
          {m.template_version_set_current()}
        </Button>
      )}
      {actions.delete && (
        <AlertDialog open={confirmOpen} onOpenChange={setConfirmOpen}>
          <AlertDialogTrigger
            render={
              <Button
                variant="ghost"
                size="sm"
                disabled={disabled}
                data-testid={`version-delete-${versionId}`}
              />
            }
          >
            <Trash data-icon="inline-start" />
            {m.common_delete()}
          </AlertDialogTrigger>
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>
                {m.template_version_delete_confirm({ id: versionId.slice(0, 8) })}
              </AlertDialogTitle>
              <AlertDialogDescription>{m.common_irreversible()}</AlertDialogDescription>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel>{m.common_cancel()}</AlertDialogCancel>
              <AlertDialogAction
                variant="destructive"
                data-testid="confirm-action"
                onClick={() => {
                  setConfirmOpen(false)
                  onAction('delete')
                }}
              >
                {m.common_delete()}
              </AlertDialogAction>
            </AlertDialogFooter>
          </AlertDialogContent>
        </AlertDialog>
      )}
    </div>
  )
}
