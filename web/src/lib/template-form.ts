import { z } from 'zod'

import type { CreateTemplateVersionRequest } from '@/api'
import { m } from '@/paraglide/messages'

// The new-version form covers build and import from api.md §2; build contexts
// are set with the CLI (api.md §8) and only carried over from an earlier
// version. Validation messages resolve in the current language.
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

// Mirrors internal/dockerfile.SecretIDs: the RUN --mount=type=secret ids in
// first-seen order, deduplicated; a mount with no resolvable id is flagged.
function parseDockerfileSecrets(text: string): { ids: string[]; missingId: boolean } {
  const ids: string[] = []
  const seen = new Set<string>()
  let missingId = false
  for (const line of logicalLines(text)) {
    const words = line.trim().split(/\s+/)
    if (words[0]?.toLowerCase() !== 'run') continue
    for (const word of words.slice(1)) {
      if (!word.startsWith('--')) break
      if (!word.startsWith('--mount=')) continue
      let type = ''
      let id = ''
      let source = ''
      let target = ''
      for (const part of word.slice('--mount='.length).split(',')) {
        const eq = part.indexOf('=')
        if (eq < 0) continue
        const key = part.slice(0, eq).toLowerCase()
        const value = part.slice(eq + 1)
        if (key === 'type') type = value
        else if (key === 'id') id = value
        else if (key === 'source') source = value
        else if (key === 'target') target = value
      }
      if (type.toLowerCase() !== 'secret') continue
      if (!id) id = source
      if (!id && target) {
        const trimmed = target.replace(/\/+$/, '')
        id = trimmed === '' ? '/' : trimmed.slice(trimmed.lastIndexOf('/') + 1)
      }
      if (!id) {
        missingId = true
        continue
      }
      if (!seen.has(id)) {
        seen.add(id)
        ids.push(id)
      }
    }
  }
  return { ids, missingId }
}

export function dockerfileSecretIds(text: string): string[] {
  return parseDockerfileSecrets(text).ids
}

// Mirrors internal/api validBuildName: the Dockerfile name grammar shared by
// context names and Secret ids, with `base` reserved for the injected base.
const buildNamePattern = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/

function validBuildName(name: string): boolean {
  return name.toLowerCase() !== 'base' && buildNamePattern.test(name)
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
    secrets: z.record(z.string(), z.string()),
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
    const { ids, missingId } = parseDockerfileSecrets(value.dockerfile)
    if (missingId) {
      ctx.addIssue({
        code: 'custom',
        path: ['dockerfile'],
        message: m.template_form_dockerfile_secret_id_missing(),
      })
    }
    for (const id of ids) {
      if (!validBuildName(id)) {
        ctx.addIssue({
          code: 'custom',
          path: ['secrets', id],
          message: m.template_form_secret_id_invalid(),
        })
      } else if (!value.secrets[id]?.trim()) {
        ctx.addIssue({
          code: 'custom',
          path: ['secrets', id],
          message: m.template_form_secret_required({ id }),
        })
      }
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
  secrets: Record<string, string>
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
    secrets: {},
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
      secrets: { ...(secrets ?? {}) },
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
  const secrets: Record<string, string> = {}
  for (const id of dockerfileSecretIds(values.dockerfile)) {
    const name = values.secrets[id]?.trim()
    if (name) secrets[id] = name
  }
  return {
    build: {
      dockerfile: values.dockerfile,
      ...(values.base ? { base: values.base } : {}),
      ...(Object.keys(values.contexts).length > 0 ? { contexts: values.contexts } : {}),
      ...(Object.keys(secrets).length > 0 ? { secrets } : {}),
    },
  }
}
