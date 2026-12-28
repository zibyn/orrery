import { useQuery } from '@tanstack/react-query'
import { createFileRoute, Link } from '@tanstack/react-router'
import { Box, ChevronRight, Plus } from 'lucide-react'
import { useState } from 'react'

import { listAll, type Sandbox, type User } from '@/api'
import { ListPager, pageSearch, usePagedList } from '@/components/list-pager'
import { PageHeader } from '@/components/page-header'
import { EmptyState, LoadingRow } from '@/components/page-parts'
import { StatusBadge } from '@/components/status-badge'
import { buttonVariants } from '@/components/ui/button'
import {
  Combobox,
  ComboboxContent,
  ComboboxEmpty,
  ComboboxInput,
  ComboboxItem,
  ComboboxList,
} from '@/components/ui/combobox'
import { Field, FieldLabel } from '@/components/ui/field'
import {
  Item,
  ItemActions,
  ItemContent,
  ItemDescription,
  ItemGroup,
  ItemMedia,
  ItemTitle,
} from '@/components/ui/item'
import { useLocale } from '@/lib/i18n'
import { countLabel } from '@/lib/labels'
import { sandboxListPollInterval } from '@/lib/sandbox'
import { cn } from '@/lib/utils'
import { m } from '@/paraglide/messages'

export const Route = createFileRoute('/_authed/sandboxes/')({
  validateSearch: pageSearch,
  component: SandboxesPage,
})

function SandboxesPage() {
  useLocale() // re-render on a language switch (see lib/i18n.tsx)
  const { user } = Route.useRouteContext()
  // An admin's list defaults to their own Sandboxes: without `owner` the API
  // already answers with the caller's, so '' means "me" (api.md §8).
  const [owner, setOwner] = useState('')

  const sandboxes = useQuery({
    queryKey: ['sandboxes', owner],
    queryFn: () =>
      listAll<Sandbox>(`/sandboxes${owner ? `?owner=${encodeURIComponent(owner)}` : ''}`),
    refetchInterval: (query) => sandboxListPollInterval(query.state.data),
  })
  const users = useQuery({
    queryKey: ['users'],
    queryFn: () => listAll<User>('/users'),
    enabled: user.is_admin,
  })

  const count = sandboxes.data?.length
  // The admin first, then the other live Users; '' (the API default) means the admin.
  const ownerOptions = [user, ...(users.data ?? []).filter((item) => item.id !== user.id && !item.deleted_at)]
  const ownerLabel = (item: User) =>
    item.id === user.id ? m.sandboxes_owner_me({ name: user.name }) : item.name

  const paged = usePagedList(sandboxes.data)
  const navigate = Route.useNavigate()

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        title={m.sandboxes_title()}
        description={m.sandboxes_description()}
        meta={countLabel(count, m.sandboxes_count_one, m.sandboxes_count_other)}
        actions={
          <>
            {user.is_admin && (
              <Field orientation="horizontal" className="w-auto">
                <FieldLabel htmlFor="sandbox-owner" className="whitespace-nowrap">
                  {m.sandboxes_owner()}
                </FieldLabel>
                {/* Searchable, since an admin may pick from dozens of Users. */}
                <Combobox
                  items={ownerOptions}
                  value={ownerOptions.find((item) => item.id === (owner || user.id)) ?? null}
                  onValueChange={(next) => {
                    setOwner(next && next.id !== user.id ? next.id : '')
                    void navigate({ to: '.', search: { page: undefined } })
                  }}
                  itemToStringLabel={ownerLabel}
                  isItemEqualToValue={(a, b) => a.id === b.id}
                  filter={(item, query) =>
                    `${item.name} ${item.email ?? ''}`.toLowerCase().includes(query.trim().toLowerCase())
                  }
                >
                  <ComboboxInput
                    id="sandbox-owner"
                    className="w-56"
                    placeholder={m.sandboxes_owner_search()}
                  />
                  <ComboboxContent>
                    <ComboboxEmpty>{m.sandboxes_owner_empty()}</ComboboxEmpty>
                    <ComboboxList>
                      {(item: User) => (
                        <ComboboxItem key={item.id} value={item}>
                          <div className="flex min-w-0 flex-col">
                            <span className="truncate">{ownerLabel(item)}</span>
                            {item.email && (
                              <span className="truncate text-xs text-muted-foreground">{item.email}</span>
                            )}
                          </div>
                        </ComboboxItem>
                      )}
                    </ComboboxList>
                  </ComboboxContent>
                </Combobox>
              </Field>
            )}
            <Link
              to="/sandboxes/new"
              className={cn(buttonVariants())}
            >
              <Plus data-icon="inline-start" />
              {m.sandboxes_new()}
            </Link>
          </>
        }
      />

      {sandboxes.isPending && <LoadingRow label={m.sandboxes_loading()} />}

      {sandboxes.data?.length === 0 && (
        <EmptyState
          className="border"
          icon={<Box />}
          title={m.sandboxes_empty_title()}
          description={m.sandboxes_empty_description()}
        />
      )}

      {sandboxes.data && sandboxes.data.length > 0 && (
        <ItemGroup>
          {paged.items.map((sandbox) => (
            // The listitem wraps the row so the row itself keeps its link role.
            <div key={sandbox.id} role="listitem">
              <Item
                variant="outline"
                render={<Link to="/sandboxes/$id" params={{ id: sandbox.id }} />}
              >
                <ItemMedia variant="icon">
                  <Box />
                </ItemMedia>
                <ItemContent>
                  <ItemTitle>{sandbox.name}</ItemTitle>
                  <ItemDescription>
                    {sandbox.cpu} CPU · {(sandbox.memory / 1024 / 1024).toFixed(0)} MiB
                    {sandbox.gpu ? ` · ${sandbox.gpu.count} GPU` : ''}
                    {sandbox.volumes?.length
                      ? ` · ${m.sandboxes_meta_volumes({ count: sandbox.volumes.length })}`
                      : ''}
                  </ItemDescription>
                </ItemContent>
                <ItemActions>
                  <StatusBadge state={sandbox.state} data-testid={`sandbox-state-${sandbox.id}`} />
                  <ChevronRight className="text-muted-foreground/50" />
                </ItemActions>
              </Item>
            </div>
          ))}
        </ItemGroup>
      )}

      <ListPager {...paged} />
    </div>
  )
}
