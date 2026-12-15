import { describe, expect, it } from 'vitest'

import { type Template, type TemplateVersion, type TemplateVersionState } from '@/api'
import {
  baseTemplateOptions,
  templateForRef,
  buildExecPollInterval,
  buildLogMode,
  buildLogView,
  isTemplateVersionTerminal,
  resolveDefaultTemplate,
  templateOwnerLabel,
  templateIsWritable,
  templateVersionsPollInterval,
  versionActions,
  versionIsCurrent,
} from './templates'

function version(overrides: Partial<TemplateVersion> = {}): TemplateVersion {
  return {
    id: 'version-1',
    template_id: 'template-1',
    digest: null,
    state: 'building',
    cause: null,
    source: 'build',
    created_at: '2026-01-01T00:00:00Z',
    ...overrides,
  }
}

function template(overrides: Partial<Template> = {}): Template {
  return {
    id: 'template-1',
    owner_id: 'user-1',
    name: 'template',
    description: '',
    current_version_id: null,
    default: false,
    default_gpu: false,
    created_at: '2026-01-01T00:00:00Z',
    ...overrides,
  }
}

describe('isTemplateVersionTerminal', () => {
  it('treats ready, failed and cancelled as terminal', () => {
    for (const state of ['ready', 'failed', 'cancelled'] as const) {
      expect(isTemplateVersionTerminal(state)).toBe(true)
    }
  })

  it('keeps building non-terminal', () => {
    expect(isTemplateVersionTerminal('building')).toBe(false)
    expect(isTemplateVersionTerminal(undefined)).toBe(false)
  })
})

describe('templateVersionsPollInterval', () => {
  it('polls every 5 seconds while any version is building', () => {
    expect(templateVersionsPollInterval([version(), version({ state: 'ready' })])).toBe(5000)
  })

  it('stops once every version is terminal', () => {
    const states: TemplateVersionState[] = ['ready', 'failed', 'cancelled']
    expect(templateVersionsPollInterval(states.map((state) => version({ state })))).toBe(false)
    expect(templateVersionsPollInterval([])).toBe(false)
    expect(templateVersionsPollInterval(undefined)).toBe(false)
  })
})

describe('versionIsCurrent', () => {
  it('matches the Template current_version_id', () => {
    expect(versionIsCurrent(template({ current_version_id: 'v1' }), 'v1')).toBe(true)
    expect(versionIsCurrent(template({ current_version_id: 'v1' }), 'v2')).toBe(false)
  })

  it('has no current version when the pointer is null or the Template is missing', () => {
    expect(versionIsCurrent(template({ current_version_id: null }), 'v1')).toBe(false)
    expect(versionIsCurrent(undefined, 'v1')).toBe(false)
  })
})

describe('buildLogMode', () => {
  it('follows the live log while the version is building', () => {
    expect(buildLogMode(version({ state: 'building', build_exec_id: 'exec-1' }))).toBe('follow')
  })

  it('reads the stored log once the version is terminal', () => {
    for (const state of ['ready', 'failed', 'cancelled'] as const) {
      expect(buildLogMode(version({ state, build_exec_id: 'exec-1' }))).toBe('stored')
    }
  })

  it('has no log without a build_exec_id', () => {
    expect(buildLogMode(version({ source: 'import' }))).toBe('none')
  })
})

describe('buildLogView', () => {
  it('shows the queue notice while the build Exec is pending, then follows once it runs', () => {
    expect(buildLogView('follow', 'pending')).toBe('queued')
    expect(buildExecPollInterval('pending')).toBe(5000)
    expect(buildLogView('follow', 'running')).toBe('follow')
    expect(buildExecPollInterval('running')).toBe(false)
  })

  it('reads the stored log when the build Exec finishes straight from pending', () => {
    expect(buildLogView('follow', 'pending')).toBe('queued')
    expect(buildLogView('follow', 'finished')).toBe('stored')
    expect(buildExecPollInterval('finished')).toBe(false)
  })

  it('keeps following while the build Exec cancels', () => {
    expect(buildLogView('follow', 'canceling')).toBe('follow')
  })

  it('waits for the Exec state before opening the follow stream', () => {
    expect(buildLogView('follow', undefined)).toBe('loading')
  })

  it('opens the follow stream when the Exec state cannot be read', () => {
    expect(buildLogView('follow', undefined, true)).toBe('follow')
  })

  it('reads the stored log of a terminal version without the Exec state', () => {
    expect(buildLogView('stored', undefined)).toBe('stored')
  })
})

describe('templateOwnerLabel', () => {
  it('labels platform Templates', () => {
    expect(templateOwnerLabel(template({ owner_id: null }), 'user-1')).toBe('Platform Template')
  })

  it("labels the caller's own Templates as You", () => {
    expect(templateOwnerLabel(template({ owner_id: 'user-1' }), 'user-1')).toBe('You')
  })

  it("falls back to the owner id for another user's Template", () => {
    expect(templateOwnerLabel(template({ owner_id: 'user-2' }), 'user-1')).toBe('user-2')
  })
})

describe('baseTemplateOptions', () => {
  it('offers every Template that has a current version, the caller itself included', () => {
    const self = template({ id: 'self', current_version_id: 'v1' })
    const ready = template({ id: 'ready', current_version_id: 'v2' })
    const platform = template({ id: 'platform', owner_id: null, current_version_id: 'v3' })
    const empty = template({ id: 'empty', current_version_id: null })
    expect(baseTemplateOptions([self, ready, platform, empty])).toEqual([self, ready, platform])
  })
})

describe('templateIsWritable', () => {
  it('lets the owner write their own Template', () => {
    expect(templateIsWritable(template({ owner_id: 'user-1' }))).toBe(true)
  })

  it('keeps Platform Templates and a missing Template read-only', () => {
    expect(templateIsWritable(template({ owner_id: null }))).toBe(false)
    expect(templateIsWritable(undefined)).toBe(false)
  })
})

describe('resolveDefaultTemplate', () => {
  const plain = template({ id: 'plain', name: 'plain', owner_id: null })
  const cpu = template({ id: 'cpu', name: 'ubuntu', owner_id: null, default: true })
  const gpu = template({
    id: 'gpu',
    name: 'cuda',
    owner_id: null,
    default_gpu: true,
  })

  it('uses the default Template without GPUs', () => {
    expect(resolveDefaultTemplate([plain, gpu, cpu], 0)).toBe(cpu)
  })

  it('prefers default_gpu when GPUs are requested', () => {
    expect(resolveDefaultTemplate([plain, cpu, gpu], 1)).toBe(gpu)
  })

  it('falls back to default when no default_gpu is configured', () => {
    expect(resolveDefaultTemplate([plain, cpu], 2)).toBe(cpu)
  })

  it('returns nothing when no matching default exists', () => {
    expect(resolveDefaultTemplate([plain], 0)).toBeUndefined()
    expect(resolveDefaultTemplate([plain, gpu], 0)).toBeUndefined()
    expect(resolveDefaultTemplate([plain], 1)).toBeUndefined()
    expect(resolveDefaultTemplate([], 1)).toBeUndefined()
  })
})

describe('versionActions', () => {
  // [state, current, writable] -> [cancel, setCurrent, delete], for a build-source version
  const cases: [TemplateVersionState, boolean, boolean, boolean, boolean, boolean][] = [
    ['building', false, true, true, false, false],
    ['building', true, true, true, false, false],
    ['ready', false, true, false, true, true],
    ['ready', true, true, false, false, false],
    ['failed', false, true, false, false, true],
    ['failed', true, true, false, false, false],
    ['cancelled', false, true, false, false, true],
    ['cancelled', true, true, false, false, false],
    ['building', false, false, false, false, false],
    ['building', true, false, false, false, false],
    ['ready', false, false, false, false, false],
    ['ready', true, false, false, false, false],
    ['failed', false, false, false, false, false],
    ['failed', true, false, false, false, false],
    ['cancelled', false, false, false, false, false],
    ['cancelled', true, false, false, false, false],
  ]

  it.each(cases)(
    'a %s version (current %s, writable %s)',
    (state, current, writable, cancel, setCurrent, remove) => {
      const owned = template({
        owner_id: writable ? 'user-1' : null,
        current_version_id: current ? 'version-1' : 'version-0',
      })
      expect(versionActions(owned, version({ state }))).toEqual({
        cancel,
        setCurrent,
        delete: remove,
      })
    },
  )

  it('offers delete on a building import, which the server cancels', () => {
    const owned = template({ owner_id: 'user-1', current_version_id: 'version-0' })
    expect(versionActions(owned, version({ source: 'import', state: 'building' }))).toEqual({
      cancel: true,
      setCurrent: false,
      delete: true,
    })
  })

  it('offers nothing while the Template is missing', () => {
    expect(versionActions(undefined, version({ state: 'ready' }))).toEqual({
      cancel: false,
      setCurrent: false,
      delete: false,
    })
  })
})

describe('templateForRef', () => {
  const platform = { id: 'p', name: 'default', owner_id: null } as Template
  const own = { id: '01a1a8d2-dfec-7a63-80b8-810708dc52de', name: 'python-ml', owner_id: 'u' } as Template

  it('maps a platform ref to the platform Template by name', () => {
    expect(templateForRef('127.0.0.1:15000/platform/default@sha256:abc', [own, platform])).toEqual({
      template: platform,
      label: 'default',
      digest: 'sha256:abc',
    })
  })

  it('maps an owned ref to its Template by id', () => {
    const ref = `reg:5000/templates/${own.id}@sha256:def`
    expect(templateForRef(ref, [platform, own]).template).toBe(own)
  })

  it('falls back to the raw ref when it has neither form', () => {
    expect(templateForRef('python:3.12', [])).toEqual({ label: 'python:3.12' })
  })
})
