import { describe, expect, it } from 'vitest'

import type { CreateTemplateVersionRequest } from '@/api'

import {
  buildTemplateVersionBody,
  dockerfileSecretIds,
  formFieldsFromRequest,
  templateVersionSchema,
} from './template-form'

describe('dockerfileSecretIds', () => {
  it('derives ids in first-seen order', () => {
    const text = 'FROM scratch\nRUN --mount=type=secret,id=token cat /run/secrets/token\n'
    expect(dockerfileSecretIds(text)).toEqual(['token'])
  })

  it('handles options, continuations, multiple mounts, comments and duplicates', () => {
    const text =
      'FROM alpine:3.22\n' +
      '# RUN --mount=type=secret,id=commented\n' +
      'RUN --mount=type=secret,target=/root/.npmrc,id=first,required=true,env=NPM_TOKEN \\\n' +
      '    --mount=type=bind,id=bound,target=/ctx \\\n' +
      '    --mount=type=secret,id=second --mount=type=secret,id=first npm ci\n' +
      'run --mount=type=secret,id=third echo --mount=type=secret,id=notaflag\n' +
      'RUN --mount=type=bind,id=ignored cat /x\n'
    expect(dockerfileSecretIds(text)).toEqual(['first', 'second', 'third'])
  })

  it('parses option keys and the mount type case-insensitively', () => {
    const text =
      'FROM scratch\n' +
      'RUN --mount=TYPE=SECRET,ID=token true\n' +
      'RUN --mount=type=Secret,ID=other true\n'
    expect(dockerfileSecretIds(text)).toEqual(['token', 'other'])
  })

  it('derives the id from the target basename when no id is given', () => {
    const text = 'FROM scratch\nRUN --mount=type=secret,target=/run/secrets/token true\n'
    expect(dockerfileSecretIds(text)).toEqual(['token'])
  })

  it('resolves the id from source before target and prefers id', () => {
    const text =
      'FROM scratch\n' +
      'RUN --mount=type=secret,source=creds,target=/run/secrets/other true\n' +
      'RUN --mount=type=secret,id=explicit,source=ignored,target=/run/secrets/ignored true\n'
    expect(dockerfileSecretIds(text)).toEqual(['creds', 'explicit'])
  })
})

const valid = {
  source: 'build',
  dockerfile: 'FROM scratch\n',
  base: '',
  contexts: {},
  secrets: {} as Record<string, string>,
  ref: '',
  authSecret: '',
}

function parse(overrides: Record<string, unknown> = {}) {
  const result = templateVersionSchema.safeParse({ ...valid, ...overrides })
  if (!result.success) throw new Error(result.error.issues[0]?.message)
  return result.data
}

describe('buildTemplateVersionBody', () => {
  it('sends only the Dockerfile for a bare build', () => {
    expect(buildTemplateVersionBody(parse())).toEqual({ build: { dockerfile: 'FROM scratch\n' } })
  })

  it('includes a base and only referenced, selected secret mappings', () => {
    const dockerfile =
      'FROM scratch\nRUN --mount=type=secret,id=npm --mount=type=secret,id=pip true\n'
    expect(
      buildTemplateVersionBody(
        parse({
          base: 'default',
          dockerfile: 'RUN --mount=type=secret,id=npm --mount=type=secret,id=pip true\n',
          secrets: { npm: 'npm-token', pip: 'pip-conf', extra: 'old-token' },
        }),
      ),
    ).toEqual({
      build: {
        dockerfile: 'RUN --mount=type=secret,id=npm --mount=type=secret,id=pip true\n',
        base: 'default',
        secrets: { npm: 'npm-token', pip: 'pip-conf' },
      },
    })
    const parsed = parse({ dockerfile, secrets: { npm: 'a', pip: 'b' } })
    if (parsed.source !== 'build') throw new Error('expected a build')
    expect(
      buildTemplateVersionBody({ ...parsed, secrets: { npm: '', pip: '' } }),
    ).toEqual({ build: { dockerfile } })
  })

  it('sends an import ref, with the auth Secret only when chosen', () => {
    const ref = 'docker.io/library/alpine@sha256:abc'
    expect(buildTemplateVersionBody(parse({ source: 'import', ref, dockerfile: '' }))).toEqual({
      import: { ref },
    })
    expect(
      buildTemplateVersionBody(parse({ source: 'import', ref: ` ${ref} `, authSecret: 'hub' })),
    ).toEqual({ import: { ref, auth_secret: 'hub' } })
  })
})

describe('templateVersionSchema', () => {
  it('requires a Dockerfile for a build', () => {
    expect(templateVersionSchema.safeParse({ ...valid, dockerfile: '  ' }).success).toBe(false)
  })

  it('rejects FROM when a base is selected', () => {
    const result = templateVersionSchema.safeParse({
      ...valid,
      base: 'py312',
      dockerfile: 'FROM base\nRUN true\n',
    })
    expect(result.success).toBe(false)
    expect(result.error?.issues[0]?.path).toEqual(['dockerfile'])
  })

  it('requires FROM when no base is selected', () => {
    const result = templateVersionSchema.safeParse({ ...valid, dockerfile: 'RUN true\n' })
    expect(result.success).toBe(false)
    expect(result.error?.issues[0]?.path).toEqual(['dockerfile'])
  })

  it('accepts build steps alone when a base is selected', () => {
    expect(
      templateVersionSchema.safeParse({
        ...valid,
        base: 'py312',
        dockerfile: 'RUN true\nCOPY . /app\n',
      }).success,
    ).toBe(true)
  })

  it('ignores commented FROM and joins continuations when checking FROM', () => {
    expect(
      templateVersionSchema.safeParse({
        ...valid,
        base: 'py312',
        dockerfile: '# FROM base\nRUN true\n',
      }).success,
    ).toBe(true)
    expect(
      templateVersionSchema.safeParse({
        ...valid,
        base: 'py312',
        dockerfile: 'RUN true\nFROM \\\n  alpine:3.22\n',
      }).success,
    ).toBe(false)
    expect(
      templateVersionSchema.safeParse({
        ...valid,
        base: 'py312',
        dockerfile: 'RUN echo \\\n  FROM base\n',
      }).success,
    ).toBe(true)
  })

  it('accepts a multi-stage Dockerfile without a base', () => {
    expect(
      templateVersionSchema.safeParse({
        ...valid,
        dockerfile: 'FROM alpine:3.22 AS build\nRUN true\nFROM build\n',
      }).success,
    ).toBe(true)
    expect(
      templateVersionSchema.safeParse({ ...valid, dockerfile: '# FROM scratch\n' }).success,
    ).toBe(false)
  })

  it('requires an import ref, by tag or digest', () => {
    const imp = { ...valid, source: 'import' }
    expect(templateVersionSchema.safeParse({ ...imp, ref: '' }).success).toBe(false)
    expect(templateVersionSchema.safeParse({ ...imp, ref: '  ' }).success).toBe(false)
    expect(templateVersionSchema.safeParse({ ...imp, ref: 'alpine:3' }).success).toBe(true)
    expect(templateVersionSchema.safeParse({ ...imp, ref: 'alpine@sha256:abc' }).success).toBe(true)
  })

  it('requires a Secret for every id referenced by the Dockerfile', () => {
    const result = templateVersionSchema.safeParse({
      ...valid,
      dockerfile: 'FROM scratch\nRUN --mount=type=secret,id=npm npm ci\n',
      secrets: {},
    })
    expect(result.success).toBe(false)
    expect(result.error?.issues.map((issue) => issue.path)).toEqual([['secrets', 'npm']])
  })

  it('reports every unchosen referenced secret and accepts chosen ones', () => {
    const dockerfile =
      'FROM scratch\nRUN --mount=type=secret,id=npm --mount=type=secret,id=pip true\n'
    const missing = templateVersionSchema.safeParse({
      ...valid,
      dockerfile,
      secrets: { npm: 'npm-token' },
    })
    expect(missing.success).toBe(false)
    expect(missing.error?.issues.map((issue) => issue.path)).toEqual([['secrets', 'pip']])
    expect(
      templateVersionSchema.safeParse({
        ...valid,
        dockerfile,
        secrets: { npm: 'npm-token', pip: 'pip-conf' },
      }).success,
    ).toBe(true)
  })

  it('accepts no secret selection when the Dockerfile has no secret mount', () => {
    expect(
      templateVersionSchema.safeParse({
        ...valid,
        dockerfile: 'FROM scratch\nRUN true\n',
        secrets: {},
      }).success,
    ).toBe(true)
  })

  it('rejects a secret mount with no resolvable id on the Dockerfile field', () => {
    const result = templateVersionSchema.safeParse({
      ...valid,
      dockerfile:
        'FROM scratch\nRUN --mount=type=secret,id= --mount=type=secret,id=token true\n',
      secrets: { token: 'token-secret' },
    })
    expect(result.success).toBe(false)
    expect(result.error?.issues.map((issue) => issue.path)).toContainEqual(['dockerfile'])
  })

  it('rejects derived secret ids the API would reject', () => {
    for (const id of ['a/b', 'base', 'BASE', 'x'.repeat(65)]) {
      const result = templateVersionSchema.safeParse({
        ...valid,
        dockerfile: `FROM scratch\nRUN --mount=type=secret,id=${id} true\n`,
        secrets: { [id]: 'npm-token' },
      })
      expect(result.success).toBe(false)
      expect(result.error?.issues.map((issue) => issue.path)).toContainEqual(['secrets', id])
    }
    expect(
      templateVersionSchema.safeParse({
        ...valid,
        dockerfile: 'FROM scratch\nRUN --mount=type=secret,id=A1.a_b-c true\n',
        secrets: { 'A1.a_b-c': 'npm-token' },
      }).success,
    ).toBe(true)
    expect(
      templateVersionSchema.safeParse({
        ...valid,
        dockerfile: `FROM scratch\nRUN --mount=type=secret,id=${'a'.repeat(64)} true\n`,
        secrets: { ['a'.repeat(64)]: 'npm-token' },
      }).success,
    ).toBe(true)
  })
})

describe('formFieldsFromRequest', () => {
  it('starts an empty build without an earlier body', () => {
    expect(formFieldsFromRequest(undefined)).toMatchObject({
      source: 'build',
      dockerfile: '',
      secrets: {},
    })
  })

  it('prefills build Secret selections by id from an earlier request', () => {
    const fields = formFieldsFromRequest({
      build: {
        dockerfile: 'FROM scratch\nRUN --mount=type=secret,id=npm npm ci\n',
        secrets: { npm: 'npm-token' },
      },
    })
    expect(fields.secrets).toEqual({ npm: 'npm-token' })
  })

  // Resubmitting the filled form must send the earlier body back unchanged.
  it.each<CreateTemplateVersionRequest>([
    { import: { ref: 'python:3.12', auth_secret: 'hub' } },
    { import: { ref: 'python:3.12' } },
    {
      build: {
        dockerfile: 'RUN --mount=type=secret,id=npm npm ci\n',
        base: 'py312',
        contexts: { assets: 'weights@018f0000-0000-7000-8000-000000000001' },
        secrets: { npm: 'npm-token' },
      },
    },
    { build: { dockerfile: 'FROM scratch\n' } },
  ])('round-trips %j', (request) => {
    const parsed = templateVersionSchema.parse(formFieldsFromRequest(request))
    expect(buildTemplateVersionBody(parsed)).toEqual(request)
  })
})
