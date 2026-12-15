import { useQuery, useQueryClient } from '@tanstack/react-query'
import { createFileRoute, Link, Navigate, useNavigate } from '@tanstack/react-router'
import { useState } from 'react'

import { api, type Template, type TemplateVersion } from '@/api'
import { PageHeader } from '@/components/page-header'
import { TemplateVersionForm } from '@/components/template-version-form'
import {
  Breadcrumb,
  BreadcrumbItem,
  BreadcrumbLink,
  BreadcrumbList,
  BreadcrumbPage,
  BreadcrumbSeparator,
} from '@/components/ui/breadcrumb'
import { useLocale } from '@/lib/i18n'
import { buildTemplateVersionBody, formFieldsFromRequest } from '@/lib/template-form'
import { templateIsWritable } from '@/lib/templates'
import { m } from '@/paraglide/messages'

export const Route = createFileRoute('/_authed/templates/$id_/versions/new')({
  // from: the version whose request fills the form.
  validateSearch: (search: Record<string, unknown>): { from?: string } => ({
    from: typeof search.from === 'string' ? search.from : undefined,
  }),
  component: NewTemplateVersionPage,
})

function NewTemplateVersionPage() {
  useLocale() // re-render on a language switch (see lib/i18n.tsx)
  const { id } = Route.useParams()
  const { from } = Route.useSearch()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  // One key per form mount: repeated submits cannot create a second version (api.md §2).
  const [idempotencyKey] = useState(() => crypto.randomUUID())

  const template = useQuery({
    queryKey: ['template', id],
    queryFn: () => api<Template>('GET', `/templates/${id}`),
  })
  const source = useQuery({
    queryKey: ['template-version', id, from],
    queryFn: () => api<TemplateVersion>('GET', `/templates/${id}/versions/${from}`),
    enabled: from !== undefined,
  })
  const name = template.data?.name ?? id

  return (
    <div className="flex max-w-3xl flex-col gap-6">
      <PageHeader
        above={
          <Breadcrumb aria-label={m.common_breadcrumb()}>
            <BreadcrumbList>
              <BreadcrumbItem>
                <BreadcrumbLink render={<Link to="/templates" />}>{m.nav_templates()}</BreadcrumbLink>
              </BreadcrumbItem>
              <BreadcrumbSeparator />
              <BreadcrumbItem>
                <BreadcrumbLink render={<Link to="/templates/$id" params={{ id }} />}>
                  {name}
                </BreadcrumbLink>
              </BreadcrumbItem>
              <BreadcrumbSeparator />
              <BreadcrumbItem>
                <BreadcrumbPage>{m.template_new_version()}</BreadcrumbPage>
              </BreadcrumbItem>
            </BreadcrumbList>
          </Breadcrumb>
        }
        title={m.template_new_version()}
        description={
          from ? m.version_new_from_description({ version: from }) : m.version_new_description()
        }
      />


      {/* A Platform Template takes no versions from the console; send the URL back to it. */}
      {template.data && !templateIsWritable(template.data) && (
        <Navigate to="/templates/$id" params={{ id }} replace />
      )}
      {templateIsWritable(template.data) && (from === undefined || source.data) && (
        <TemplateVersionForm
          key={from ?? ''}
          initial={formFieldsFromRequest(source.data?.request)}
          onCancel={() => navigate({ to: '/templates/$id', params: { id } })}
          onSubmit={async (values) => {
            const created = await api<TemplateVersion>(
              'POST',
              `/templates/${id}/versions`,
              buildTemplateVersionBody(values),
              { 'Idempotency-Key': idempotencyKey },
            )
            await queryClient.invalidateQueries({ queryKey: ['template-versions', id] })
            await queryClient.invalidateQueries({ queryKey: ['template', id] })
            void navigate({ to: '/templates/$id', params: { id }, search: { version: created.id } })
          }}
        />
      )}
    </div>
  )
}
