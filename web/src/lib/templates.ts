import type { ExecState, Template, TemplateVersion, TemplateVersionState } from '@/api'
import { m } from '@/paraglide/messages'

// api.md §8: lists poll every 5 s while a resource is non-terminal.
const LIST_INTERVAL_MS = 5000

export function isTemplateVersionTerminal(state: TemplateVersionState | undefined): boolean {
  return state === 'ready' || state === 'failed' || state === 'cancelled'
}

export function templateVersionsPollInterval(items: TemplateVersion[] | undefined): number | false {
  return items?.some((version) => !isTemplateVersionTerminal(version.state)) ? LIST_INTERVAL_MS : false
}

export function versionIsCurrent(template: Template | undefined, versionId: string): boolean {
  return template?.current_version_id === versionId
}

// A build log follows the live Exec while the version is building and reads
// the stored Output pages once it is terminal (api.md §3, §8).
export function buildLogMode(version: TemplateVersion): 'follow' | 'stored' | 'none' {
  if (!version.build_exec_id) return 'none'
  return version.state === 'building' ? 'follow' : 'stored'
}

// A building version's Exec stays pending while it waits for admission and has
// no frames yet, so the log shows a queue notice until the Exec runs; one that
// finishes straight from pending has only its stored result (api.md §3).
export function buildLogView(
  mode: 'follow' | 'stored',
  execState: ExecState | undefined,
  execFailed = false,
): 'loading' | 'queued' | 'follow' | 'stored' {
  if (mode === 'stored' || execState === 'finished') return 'stored'
  // An unreadable Exec state falls back to the follow stream, which reports its own errors.
  if (execState === undefined) return execFailed ? 'follow' : 'loading'
  return execState === 'pending' ? 'queued' : 'follow'
}

export function buildExecPollInterval(state: ExecState | undefined): number | false {
  return state === 'pending' ? LIST_INTERVAL_MS : false
}

// Platform Templates come only from deployment configuration, so
// the console shows write controls only on owned Templates.
export function templateIsWritable(template: Template | undefined): boolean {
  return !!template && template.owner_id !== null
}

// A build base resolves to the named Template's current version, so the server
// refuses one without a current version; a Template may base on its own.
export function baseTemplateOptions(templates: Template[]): Template[] {
  return templates.filter((item) => item.current_version_id !== null)
}

// The platform Template a Sandbox create with no Template resolves to:
// `default_gpu` when GPUs are requested and present, otherwise `default`
// (api.md §3). The server makes this choice; the form mirrors it.
export function resolveDefaultTemplate(
  templates: Template[],
  gpuCount: number,
): Template | undefined {
  const fallback = templates.find((item) => item.default)
  if (gpuCount > 0) return templates.find((item) => item.default_gpu) ?? fallback
  return fallback
}

export type VersionAction = 'cancel' | 'setCurrent' | 'delete'

// The row actions a version offers on the detail page; the current version
// cannot be deleted, so the console offers no Delete for it (api.md §2).
export function versionActions(
  template: Template | undefined,
  version: TemplateVersion,
): Record<VersionAction, boolean> {
  const writable = templateIsWritable(template)
  const current = versionIsCurrent(template, version.id)
  return {
    cancel: writable && version.state === 'building',
    setCurrent: writable && version.state === 'ready' && !current,
    // The server refuses to delete a running build; it must be cancelled first.
    delete: writable && !current && !(version.source === 'build' && version.state === 'building'),
  }
}

export function templateOwnerLabel(template: Template, currentUserId: string | undefined): string {
  if (template.owner_id === null) return m.template_owner_platform()
  if (currentUserId && template.owner_id === currentUserId) return m.template_owner_you()
  return template.owner_id
}

// A Sandbox reports the resolved image ref (<registry>/platform/<name>@<digest>
// or <registry>/templates/<id>@<digest>); find the Template it came from.
export function templateForRef(
  ref: string,
  templates: Template[],
): { template?: Template; label: string; digest?: string } {
  const match = /\/(platform\/([^/@]+)|templates\/([0-9a-f-]{36}))(?:@(sha256:[0-9a-f]+))?$/.exec(ref)
  if (!match) return { label: ref }
  const [, , platformName, templateId, digest] = match
  const template = templates.find((item) =>
    platformName ? item.owner_id === null && item.name === platformName : item.id === templateId,
  )
  return { template, label: template?.name ?? platformName ?? templateId, digest }
}
