import { useQuery } from '@tanstack/react-query'
import { createFileRoute, Link } from '@tanstack/react-router'
import { Layers, Plus } from 'lucide-react'

import { listAll, type Template } from '@/api'
import { ListPager, pageSearch, usePagedList } from '@/components/list-pager'
import { PageHeader } from '@/components/page-header'
import { Badge } from '@/components/ui/badge'
import { buttonVariants } from '@/components/ui/button'
import { Empty, EmptyDescription, EmptyHeader, EmptyMedia, EmptyTitle } from '@/components/ui/empty'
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
import { useLocale } from '@/lib/i18n'
import { templateOwnerLabel } from '@/lib/templates'
import { formatTimestamp } from '@/lib/tokens'
import { cn } from '@/lib/utils'
import { m } from '@/paraglide/messages'

export const Route = createFileRoute('/_authed/templates/')({
  validateSearch: pageSearch,
  component: TemplatesPage,
})

function TemplatesPage() {
  useLocale() // re-render on a language switch (see lib/i18n.tsx)
  const { user } = Route.useRouteContext()
  const templates = useQuery({
    queryKey: ['templates'],
    queryFn: () => listAll<Template>('/templates'),
  })

  const count = templates.data?.length

  const paged = usePagedList(templates.data)

  return (
    <div className="flex flex-col gap-6">
      <PageHeader
        title={m.templates_title()}
        description={m.templates_description()}
        meta={
          count === undefined
            ? undefined
            : count === 1
              ? m.templates_count_one({ count })
              : m.templates_count_other({ count })
        }
        actions={
          <Link
            to="/templates/new"
            className={cn(buttonVariants())}
          >
            <Plus data-icon="inline-start" />
            {m.templates_new()}
          </Link>
        }
      />

      {templates.isPending && (
        <div className="flex items-center gap-2 py-8 text-sm text-muted-foreground">
          <Spinner />
          {m.templates_loading()}
        </div>
      )}

      {templates.data?.length === 0 && (
        <Empty className="border">
          <EmptyHeader>
            <EmptyMedia variant="icon">
              <Layers />
            </EmptyMedia>
            <EmptyTitle>{m.templates_empty_title()}</EmptyTitle>
            <EmptyDescription>{m.templates_empty_description()}</EmptyDescription>
          </EmptyHeader>
        </Empty>
      )}

      {templates.data && templates.data.length > 0 && (
        <ItemGroup>
          {paged.items.map((template) => (
            // The row itself is the link, so the listitem role goes on a wrapper.
            <div key={template.id} role="listitem">
              <Item
                variant="outline"
                data-testid={`template-${template.id}`}
                render={<Link to="/templates/$id" params={{ id: template.id }} />}
              >
                <ItemMedia variant="icon">
                  <Layers />
                </ItemMedia>
                <ItemContent>
                  <ItemTitle className="line-clamp-none flex-wrap">
                    {template.name}
                    {template.default && (
                      <Badge variant="secondary" data-testid={`template-default-${template.id}`}>
                        {m.template_badge_default()}
                      </Badge>
                    )}
                    {template.default_gpu && (
                      <Badge variant="secondary" data-testid={`template-default-gpu-${template.id}`}>
                        {m.template_badge_default_gpu()}
                      </Badge>
                    )}
                  </ItemTitle>
                  {template.description && (
                    <ItemDescription data-testid={`template-description-${template.id}`}>
                      {template.description}
                    </ItemDescription>
                  )}
                  <ItemDescription>
                    {templateOwnerLabel(template, user.id)} ·{' '}
                    {m.common_created({ time: formatTimestamp(template.created_at) })}
                  </ItemDescription>
                </ItemContent>
                <ItemActions className="hidden flex-col items-end gap-0.5 sm:flex">
                  <span className="text-xs text-muted-foreground">
                    {m.templates_current_version()}
                  </span>
                  {template.current_version_id ? (
                    <span className="font-mono text-xs">{template.current_version_id.slice(0, 8)}</span>
                  ) : (
                    <span className="text-xs text-muted-foreground">{m.template_no_current()}</span>
                  )}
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
