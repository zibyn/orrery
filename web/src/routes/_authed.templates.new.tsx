import { useQueryClient } from '@tanstack/react-query'
import { createFileRoute, Link, useNavigate } from '@tanstack/react-router'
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
import { Field, FieldLabel } from '@/components/ui/field'
import { Input } from '@/components/ui/input'
import { Textarea } from '@/components/ui/textarea'
import { useLocale } from '@/lib/i18n'
import { buildTemplateVersionBody, formFieldsFromRequest } from '@/lib/template-form'
import { m } from '@/paraglide/messages'

export const Route = createFileRoute('/_authed/templates/new')({
  component: NewTemplatePage,
})

// A Template and its first version in one form. If the version is rejected,
// the Template already exists: a resubmit reuses it and keeps its name.
function NewTemplatePage() {
  useLocale() // re-render on a language switch (see lib/i18n.tsx)
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [name, setName] = useState('')
  const [description, setDescription] = useState('')
  const [created, setCreated] = useState<Template>()
  // One key per form mount: repeated submits cannot create a second Template or
  // version; the key is unique per endpoint, so both requests share it (api.md §2).
  const [idempotencyKey] = useState(() => crypto.randomUUID())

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
                <BreadcrumbPage>{m.templates_new()}</BreadcrumbPage>
              </BreadcrumbItem>
            </BreadcrumbList>
          </Breadcrumb>
        }
        title={m.templates_new()}
        description={m.templates_new_description()}
      />
      <TemplateVersionForm
        initial={formFieldsFromRequest(undefined)}
        above={
          <>
            <Field>
              <FieldLabel htmlFor="template-name">{m.common_name()}</FieldLabel>
              <Input
                id="template-name"
                value={created?.name ?? name}
                disabled={created !== undefined}
                onChange={(e) => setName(e.target.value)}
                autoComplete="off"
              />
            </Field>
            <Field>
              <FieldLabel htmlFor="template-description">{m.common_description()}</FieldLabel>
              <Textarea
                id="template-description"
                rows={2}
                maxLength={1024}
                value={created ? created.description : description}
                disabled={created !== undefined}
                onChange={(e) => setDescription(e.target.value)}
              />
            </Field>
          </>
        }
        onCancel={() => navigate({ to: '/templates' })}
        onSubmit={async (values) => {
          let template = created
          if (!template) {
            if (!name.trim()) throw new Error(m.templates_enter_name())
            const trimmedDescription = description.trim()
            template = await api<Template>(
              'POST',
              '/templates',
              {
                name: name.trim(),
                ...(trimmedDescription ? { description: trimmedDescription } : {}),
              },
              { 'Idempotency-Key': idempotencyKey },
            )
            setCreated(template)
            await queryClient.invalidateQueries({ queryKey: ['templates'] })
          }
          const version = await api<TemplateVersion>(
            'POST',
            `/templates/${template.id}/versions`,
            buildTemplateVersionBody(values),
            { 'Idempotency-Key': idempotencyKey },
          )
          void navigate({
            to: '/templates/$id',
            params: { id: template.id },
            search: { version: version.id },
          })
        }}
      />
    </div>
  )
}
