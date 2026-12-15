import { z } from 'zod'

import type { CreateTemplateVersionRequest } from '@/api'
import { m } from '@/paraglide/messages'

// The new-version form covers build and import from api.md §2; build contexts
// are set with the CLI (api.md §8) and only carried over from an earlier
// version. Validation messages resolve in the current language.
const secretRow = z
  .object({ id: z.string().trim(), name: z.string().trim() })
  .refine((row) => !row.id === !row.name, { error: () => m.template_form_secret_incomplete() })

// Mirrors internal/dockerfile.LogicalLines: joins continuations and drops
// full-line comments so base/FROM validation sees the same instructions.
function logicalLines(text: string): string[] {
  const lines: string[] = []
  let current = ''
  for (const raw of text.split('\n')) {
    const line = raw.endsWith('\r') ? raw.slice(0, -1) : raw
    if (current === '') {
      const trimmed = line.trim()
      if (trimmed === '' || trimmed.startsWith('#')) continue
    }
    let trimmed = line.replace(/[ \t]+$/, '')
    const continuation = trimmed.endsWith('\\')
    if (continuation) {
      trimmed = trimmed.slice(0, -1).replace(/[ \t]+$/, '')
    }
    if (current !== '') current += ' '
    current += trimmed.trim()
    if (!continuation) {
      lines.push(current)
      current = ''
    }
  }
  if (current !== '') lines.push(current)
  return lines
}

function hasFromInstruction(text: string): boolean {
  return logicalLines(text).some((line) => {
    const first = line.trim().split(/\s+/)[0]
    return first?.toUpperCase() === 'FROM'
  })
}

const buildSchema = z
  .object({
    source: z.literal('build'),
    dockerfile: z.string().refine((text) => text.trim() !== '', {
      error: () => m.template_form_dockerfile_required(),
    }),
    base: z.string(),
    contexts: z.record(z.string(), z.string()),
    // The request body maps id to Secret, so a repeated id would drop a row.
    secrets: z.array(secretRow).superRefine((rows, ctx) => {
      const seen = new Set<string>()
      rows.forEach((row, index) => {
        if (row.id && seen.has(row.id)) {
          ctx.addIssue({ code: 'custom', path: [index, 'id'], message: m.template_form_secret_duplicate() })
        }
        seen.add(row.id)
      })
    }),
  })
  .superRefine((value, ctx) => {
    if (value.dockerfile.trim() === '') return
    const from = hasFromInstruction(value.dockerfile)
    if (value.base && from) {
      ctx.addIssue({
        code: 'custom',
        path: ['dockerfile'],
        message: m.template_form_dockerfile_base_from_forbidden(),
      })
    } else if (!value.base && !from) {
      ctx.addIssue({
        code: 'custom',
        path: ['dockerfile'],
        message: m.template_form_dockerfile_from_required(),
      })
    }
  })

// The server's `invalid` stays authoritative; it resolves a tag to its digest.
const importSchema = z.object({
  source: z.literal('import'),
  ref: z.string().trim().min(1, { error: () => m.template_form_ref_required() }),
  authSecret: z.string(),
})

export const templateVersionSchema = z.discriminatedUnion('source', [buildSchema, importSchema])

export type TemplateVersionFormValues = z.infer<typeof templateVersionSchema>

// The form's fields hold both sources at once, so switching source keeps input.
export type TemplateVersionFormFields = {
  source: 'build' | 'import'
  dockerfile: string
  base: string
  contexts: Record<string, string>
  secrets: { id: string; name: string }[]
  ref: string
  authSecret: string
}

// formFieldsFromRequest fills the form from the body an earlier version was
// created from; no body gives an empty build form.
export function formFieldsFromRequest(
  request: CreateTemplateVersionRequest | undefined,
): TemplateVersionFormFields {
  const fields: TemplateVersionFormFields = {
    source: 'build',
    dockerfile: '',
    base: '',
    contexts: {},
    secrets: [],
    ref: '',
    authSecret: '',
  }
  if (request && 'import' in request) {
    return {
      ...fields,
      source: 'import',
      ref: request.import.ref,
      authSecret: request.import.auth_secret ?? '',
    }
  }
  if (request && 'build' in request) {
    const { dockerfile, base, contexts, secrets } = request.build
    return {
      ...fields,
      dockerfile,
      base: base ?? '',
      contexts: contexts ?? {},
      secrets: Object.entries(secrets ?? {}).map(([id, name]) => ({ id, name })),
    }
  }
  return fields
}

export function buildTemplateVersionBody(
  values: TemplateVersionFormValues,
): CreateTemplateVersionRequest {
  if (values.source === 'import') {
    return {
      import: { ref: values.ref, ...(values.authSecret ? { auth_secret: values.authSecret } : {}) },
    }
  }
  const secrets = Object.fromEntries(
    values.secrets.filter((row) => row.id).map((row) => [row.id, row.name]),
  )
  return {
    build: {
      dockerfile: values.dockerfile,
      ...(values.base ? { base: values.base } : {}),
      ...(Object.keys(values.contexts).length > 0 ? { contexts: values.contexts } : {}),
      ...(Object.keys(secrets).length > 0 ? { secrets } : {}),
    },
  }
}
