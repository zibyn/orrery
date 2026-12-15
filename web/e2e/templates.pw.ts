import { expect, test, type Page } from '@playwright/test'

import { assertConsoleScope, origin, signIn, watchRequests } from './harness'

type CapabilityEntry = { name: string; value: string }
type NodeList = { items: { capabilities?: { entries?: CapabilityEntry[] } }[] }
type ListedTemplate = {
  id: string
  name: string
  description: string
  owner_id: string | null
  default: boolean
  default_gpu: boolean
}

// The local e2e Agent reports template_build=enforced only when its BuildKit
// self-check succeeds (runtime.md §12). Without it a build cannot run.
async function templateBuildSupported(page: Page): Promise<boolean> {
  const res = await page.context().request.get(`${origin}/api/v1/nodes?limit=200`)
  if (!res.ok()) return false
  const nodes = (await res.json()) as NodeList
  return nodes.items.some((node) =>
    (node.capabilities?.entries ?? []).some(
      (entry) => entry.name === 'template_build' && entry.value === 'enforced',
    ),
  )
}

test('console-parity: list Templates, watch a build change state and read its log', async ({
  page,
}) => {
  const requests = watchRequests(page)

  await signIn(page, { returnTo: '/templates' })
  await expect(page).toHaveURL(/\/templates$/)

  const buildsSupported = await templateBuildSupported(page)

  // Create a Template and trigger a build through the API (the console form
  // has its own cases below).
  const templateName = `pw-template-${Date.now()}`
  const created = await page
    .context()
    .request.post(`${origin}/api/v1/templates`, { data: { name: templateName } })
  expect(created.status()).toBe(201)
  const template = (await created.json()) as { id: string }

  const listed = await page.context().request.get(`${origin}/api/v1/templates?limit=200`)
  expect(listed.status()).toBe(200)
  const platformTemplates = ((await listed.json()) as {
    items: { name: string; owner_id: string | null }[]
  }).items.filter((item) => item.owner_id === null)

  // A slow RUN keeps the building state observable in the console. Without a
  // platform base, FROM scratch needs no pull and still exercises BuildKit.
  const build = platformTemplates[0]
    ? { dockerfile: 'RUN sleep 15\n', base: platformTemplates[0].name }
    : { dockerfile: 'FROM scratch\n' }
  const createdVersion = await page
    .context()
    .request.post(`${origin}/api/v1/templates/${template.id}/versions`, { data: { build } })
  expect(createdVersion.status()).toBe(201)
  const version = (await createdVersion.json()) as { id: string; build_exec_id?: string }
  expect(version.build_exec_id, 'a build version carries its build Exec id').toBeTruthy()

  // The list shows the new Template, and the detail page shows the version.
  await page.goto('/templates')
  await expect(page.getByRole('link', { name: templateName })).toBeVisible()
  await page.getByRole('link', { name: templateName }).click()
  await expect(page).toHaveURL(new RegExp(`/templates/${template.id}$`))

  const state = page.getByTestId(`version-state-${version.id}`)
  await expect(state).toBeVisible()

  if (buildsSupported) {
    await expect(state).toHaveText('building', { timeout: 15_000 })

    // Following the build log while the version is building uses the
    // WebSocket output surface; the stored log is re-read afterwards.
    await page.getByTestId(`build-log-link-${version.id}`).click()
    await expect(page).toHaveURL(new RegExp(`version=${version.id}`))
    await expect(page.locator('.xterm-rows')).not.toHaveText('', { timeout: 60_000 })
    // Each inner wait stays well below the 300 s per-test timeout so a later
    // assertion still has its own window to fail in.
    await expect(page.getByTestId('build-log-result')).toHaveText(/^Finished: exited/, {
      timeout: 120_000,
    })
    // The version becomes ready and the current pointer moves to it.
    await expect(state).toHaveText('ready', { timeout: 120_000 })
    await expect(page.getByTestId(`version-current-${version.id}`)).toBeVisible({
      timeout: 120_000,
    })
  } else {
    const reason =
      'build log assertion skipped: no Node reports template_build=enforced (BuildKit is unavailable in this deployment)'
    test.info().annotations.push({ type: 'skip', description: reason })
    console.warn(reason)
    await expect(state, reason).toHaveText(/ready|failed|cancelled/, { timeout: 120_000 })
  }

  assertConsoleScope(requests)
})

test('console: create a Template with its first version, reject a duplicate name, then delete it', async ({
  page,
}) => {
  const requests = watchRequests(page)

  await signIn(page, { returnTo: '/templates' })
  await expect(page).toHaveURL(/\/templates$/)

  // The import itself may fail without registry access; the console owns
  // creating the Template and its version in one submit.
  const templateName = `pw-console-template-${Date.now()}`
  const description = 'Playwright template description'
  const ref = `docker.io/library/busybox@sha256:${'a'.repeat(64)}`
  await page.getByRole('link', { name: 'New Template' }).click()
  await expect(page).toHaveURL(/\/templates\/new$/)
  await page.getByLabel('Name').fill(templateName)
  await page.getByLabel('Description').fill(description)
  await page.getByLabel('Source').selectOption('import')
  await page.getByLabel('Image ref').fill(ref)
  await page.getByRole('button', { name: 'Create version' }).click()

  // Creating lands on the new Template's detail page, its version selected.
  await expect(page).toHaveURL(/\/templates\/[^/?]+\?version=/)
  await expect(page.getByRole('heading', { name: templateName })).toBeVisible()
  await expect(page.getByTestId('template-description')).toHaveText(description)
  const detailUrl = page.url().split('?')[0]
  const templateId = detailUrl.split('/').pop()!

  // A duplicate name shows the server's problem detail and stays on the form.
  await page.goto('/templates/new')
  await page.getByLabel('Name').fill(templateName)
  await page.getByLabel('Source').selectOption('import')
  await page.getByLabel('Image ref').fill(ref)
  await page.getByRole('button', { name: 'Create version' }).click()
  await expect(page.locator('[data-sonner-toast]')).not.toBeEmpty()
  await expect(page).toHaveURL(/\/templates\/new$/)

  // The list shows the Template's description as well.
  await page.goto('/templates')
  await expect(page.getByTestId(`template-description-${templateId}`)).toHaveText(description)

  // Deleting after confirming returns to the list, without the Template.
  await page.goto(detailUrl)
  // The failed import's row has its own Delete; target the Template's.
  await page.getByTestId('template-delete').click()
  await page.getByTestId('confirm-action').click()
  await expect(page).toHaveURL(/\/templates$/)
  await expect(page.getByRole('heading', { name: 'Templates' })).toBeVisible()
  await expect(page.getByRole('link', { name: templateName })).toHaveCount(0)

  assertConsoleScope(requests)
})

test('console: a Platform Template shows no Delete action', async ({ page }) => {
  await signIn(page, { returnTo: '/templates' })

  const listed = await page.context().request.get(`${origin}/api/v1/templates?limit=200`)
  expect(listed.status()).toBe(200)
  const platform = (
    (await listed.json()) as { items: { id: string; owner_id: string | null }[] }
  ).items.find((item) => item.owner_id === null)
  test.skip(!platform, 'no Platform Template is configured in this deployment')
  if (!platform) return

  await page.goto(`/templates/${platform.id}`)
  await expect(page.getByRole('heading', { level: 1 })).toBeVisible()
  await expect(page.getByText('Platform Template', { exact: true })).toBeVisible()
  await expect(page.getByRole('button', { name: 'Delete', exact: true })).toHaveCount(0)
  await expect(page.locator('[data-testid^="version-cancel-"]')).toHaveCount(0)
  await expect(page.locator('[data-testid^="version-set-current-"]')).toHaveCount(0)
  await expect(page.getByRole('link', { name: 'New TemplateVersion' })).toHaveCount(0)
})

test('console: Platform Templates show default badges and descriptions in the list', async ({
  page,
}) => {
  const requests = watchRequests(page)

  await signIn(page, { returnTo: '/templates' })
  await expect(page).toHaveURL(/\/templates$/)

  const listed = await page.context().request.get(`${origin}/api/v1/templates?limit=200`)
  expect(listed.status()).toBe(200)
  const platformTemplates = ((await listed.json()) as { items: ListedTemplate[] }).items.filter(
    (item) => item.owner_id === null,
  )
  const cpuDefault = platformTemplates.find((item) => item.default)
  const gpuDefault = platformTemplates.find((item) => item.default_gpu)
  test.skip(!cpuDefault, 'no default Platform Template is configured in this deployment')
  if (!cpuDefault) return
  expect(
    cpuDefault.description,
    'the deployment default Platform Template carries a description',
  ).not.toBe('')

  await expect(page.getByTestId(`template-default-${cpuDefault.id}`)).toHaveText('CPU default')
  await expect(page.getByTestId(`template-description-${cpuDefault.id}`)).toHaveText(
    cpuDefault.description,
  )
  if (gpuDefault) {
    await expect(page.getByTestId(`template-default-gpu-${gpuDefault.id}`)).toHaveText(
      'GPU default',
    )
    if (gpuDefault.description) {
      await expect(page.getByTestId(`template-description-${gpuDefault.id}`)).toHaveText(
        gpuDefault.description,
      )
    }
  }

  await page.getByRole('group', { name: 'Language' }).getByRole('button', { name: '中文' }).click()
  await expect(page.getByTestId(`template-default-${cpuDefault.id}`)).toHaveText('CPU 默认')
  if (gpuDefault) {
    await expect(page.getByTestId(`template-default-gpu-${gpuDefault.id}`)).toHaveText('GPU 默认')
  }

  assertConsoleScope(requests)
})

test('console: the Sandbox create form Deployment default names the resolved Platform Template', async ({
  page,
}) => {
  const requests = watchRequests(page)

  await signIn(page, { returnTo: '/sandboxes/new' })
  await expect(page).toHaveURL(/\/sandboxes\/new$/)

  const listed = await page.context().request.get(`${origin}/api/v1/templates?limit=200`)
  expect(listed.status()).toBe(200)
  const platformTemplates = ((await listed.json()) as { items: ListedTemplate[] }).items.filter(
    (item) => item.owner_id === null,
  )
  const cpuDefault = platformTemplates.find((item) => item.default)
  const gpuDefault = platformTemplates.find((item) => item.default_gpu)
  test.skip(!cpuDefault, 'no default Platform Template is configured in this deployment')
  if (!cpuDefault) return
  expect(
    cpuDefault.description,
    'the deployment default Platform Template carries a description',
  ).not.toBe('')

  const cpuLabel = `${cpuDefault.name} — ${cpuDefault.description}`
  await expect(
    page.getByLabel('Template').locator('option[value=""]'),
  ).toHaveText(`Deployment default: ${cpuLabel}`)

  // A GPU request resolves the GPU default when the deployment configures one.
  if (gpuDefault) {
    await page.getByLabel('GPUs').fill('1')
    const gpuLabel = gpuDefault.description
      ? `${gpuDefault.name} — ${gpuDefault.description}`
      : gpuDefault.name
    await expect(
      page.getByLabel('Template').locator('option[value=""]'),
    ).toHaveText(`Deployment default: ${gpuLabel}`)
    await page.getByLabel('GPUs').fill('0')
    await expect(
      page.getByLabel('Template').locator('option[value=""]'),
    ).toHaveText(`Deployment default: ${cpuLabel}`)
  }

  // The resolved option is localized too.
  await page.getByRole('group', { name: 'Language' }).getByRole('button', { name: '中文' }).click()
  await expect(
    page.getByLabel('模板').locator('option[value=""]'),
  ).toHaveText(`部署默认：${cpuLabel}`)

  assertConsoleScope(requests)
})

// Creates an owned Template and starts one build per Dockerfile through the
// API, so these cases do not depend on the console's New version form.
async function templateWithBuilds(
  page: Page,
  builds: { dockerfile: string; base?: string }[],
): Promise<{ templateId: string; versionIds: string[] }> {
  const request = page.context().request
  const created = await request.post(`${origin}/api/v1/templates`, {
    data: { name: `pw-versions-${Date.now()}` },
  })
  expect(created.status()).toBe(201)
  const templateId = ((await created.json()) as { id: string }).id
  const versionIds: string[] = []
  for (const build of builds) {
    const res = await request.post(`${origin}/api/v1/templates/${templateId}/versions`, {
      data: { build },
    })
    expect(res.status()).toBe(201)
    versionIds.push(((await res.json()) as { id: string }).id)
  }
  return { templateId, versionIds }
}

test('console: cancel a building version', async ({ page }) => {
  const requests = watchRequests(page)
  await signIn(page, { returnTo: '/templates' })
  test.skip(!(await templateBuildSupported(page)), 'no Node reports template_build=enforced')

  const listed = await page.context().request.get(`${origin}/api/v1/templates?limit=200`)
  const platform = (
    (await listed.json()) as { items: { name: string; owner_id: string | null }[] }
  ).items.find((item) => item.owner_id === null)
  // A slow RUN needs a base image; FROM scratch finishes before it can be cancelled.
  test.skip(!platform, 'no Platform Template to build a slow version on')
  if (!platform) return

  const { templateId, versionIds } = await templateWithBuilds(page, [
    { dockerfile: 'RUN sleep 120\n', base: platform.name },
  ])
  const [version] = versionIds
  await page.goto(`/templates/${templateId}`)
  await expect(page.getByTestId(`version-state-${version}`)).toHaveText('building')
  // A running build must be cancelled before it can be deleted.
  await expect(page.getByTestId(`version-delete-${version}`)).toHaveCount(0)

  await page.getByTestId(`version-cancel-${version}`).click()
  await expect(page.getByTestId(`version-state-${version}`)).toHaveText('cancelled', {
    timeout: 60_000,
  })
  await expect(page.getByTestId(`version-cancel-${version}`)).toHaveCount(0)

  assertConsoleScope(requests)
})

test('console: set a version as current, and delete only a non-current one', async ({
  page,
}) => {
  const requests = watchRequests(page)
  await signIn(page, { returnTo: '/templates' })
  test.skip(!(await templateBuildSupported(page)), 'no Node reports template_build=enforced')

  const { templateId, versionIds } = await templateWithBuilds(page, [
    { dockerfile: 'FROM scratch\n' },
    { dockerfile: 'FROM scratch\nLABEL second=1\n' },
  ])
  const [first, second] = versionIds
  const setCurrent = async (version: string) => {
    const res = await page
      .context()
      .request.put(`${origin}/api/v1/templates/${templateId}/current`, { data: { version } })
    expect(res.status()).toBe(200)
  }

  await page.goto(`/templates/${templateId}`)
  for (const id of versionIds) {
    await expect(page.getByTestId(`version-state-${id}`)).toHaveText('ready', {
      timeout: 120_000,
    })
  }
  // The pointer follows whichever build became ready last; pin it to the second.
  await setCurrent(second)
  await page.reload()
  await expect(page.getByTestId(`version-current-${second}`)).toBeVisible()
  await expect(page.getByTestId(`version-delete-${second}`)).toHaveCount(0)
  await expect(page.getByTestId(`version-set-current-${second}`)).toHaveCount(0)

  // Set the first version as current; the header and the badge follow.
  await page.getByTestId(`version-set-current-${first}`).click()
  await expect(page.getByTestId(`version-current-${first}`)).toBeVisible()
  await expect(page.getByText(/^current TemplateVersion/)).toContainText(first)
  await expect(page.getByTestId(`version-delete-${first}`)).toHaveCount(0)

  // Move the pointer back behind the page's back: the server refuses to
  // delete the current version and the console shows its problem detail.
  await setCurrent(second)
  await page.getByTestId(`version-delete-${second}`).click()
  await page.getByTestId('confirm-action').click()
  await expect(page.locator('[data-sonner-toast]')).toContainText('current')
  await expect(page.getByTestId(`version-${second}`)).toBeVisible()

  // Deleting a non-current version after confirming removes it from the table.
  await page.reload()
  await expect(page.getByTestId(`version-current-${second}`)).toBeVisible()
  await page.getByTestId(`version-delete-${first}`).click()
  await page.getByTestId('confirm-action').click()
  await expect(page.getByTestId(`version-${first}`)).toHaveCount(0)

  assertConsoleScope(requests)
})

async function createTemplateViaApi(page: Page, prefix: string): Promise<string> {
  const created = await page
    .context()
    .request.post(`${origin}/api/v1/templates`, { data: { name: `${prefix}-${Date.now()}` } })
  expect(created.status()).toBe(201)
  return ((await created.json()) as { id: string }).id
}

// The build log card shows the live log, the queue notice or the stored result.
function buildLogShown(page: Page) {
  return page
    .getByTestId('build-log-queued')
    .or(page.locator('.xterm'))
    .or(page.getByTestId('build-log-result'))
    .first()
}

test('console: build a new version and land on its build log, one Idempotency-Key per form', async ({
  page,
}) => {
  const requests = watchRequests(page)
  await signIn(page, { returnTo: '/templates' })
  const templateId = await createTemplateViaApi(page, 'pw-console-build')

  await page.goto(`/templates/${templateId}`)
  await page.getByRole('link', { name: 'New TemplateVersion' }).click()
  await expect(page).toHaveURL(new RegExp(`/templates/${templateId}/versions/new$`))

  // The first response is lost on the way back, so the User submits again.
  // Both submits carry the same key and the server returns the same version.
  const keys: string[] = []
  let firstVersionId = ''
  await page.route(`**/api/v1/templates/${templateId}/versions`, async (route) => {
    keys.push((await route.request().headerValue('idempotency-key')) ?? '')
    const response = await route.fetch()
    if (keys.length === 1) {
      firstVersionId = ((await response.json()) as { id: string }).id
      await route.fulfill({ status: 503, json: { code: 'unavailable', detail: 'lost' } })
      return
    }
    await route.fulfill({ response })
  })

  await page.getByLabel('Dockerfile', { exact: true }).fill('FROM scratch\n')
  await page.getByRole('button', { name: 'Create version' }).click()
  await expect(page.locator('[data-sonner-toast]')).not.toBeEmpty()
  await page.getByRole('button', { name: 'Create version' }).click()

  await expect(page).toHaveURL(new RegExp(`/templates/${templateId}\\?version=${firstVersionId}`))
  expect(keys).toHaveLength(2)
  expect(keys[0]).not.toBe('')
  expect(keys[1]).toBe(keys[0])
  await expect(page.getByTestId(`version-state-${firstVersionId}`)).toBeVisible()
  await expect(buildLogShown(page)).toBeVisible({ timeout: 30_000 })

  assertConsoleScope(requests)
})

test('console: the build form validates base/FROM and derives build Secrets from Dockerfile references', async ({
  page,
}) => {
  const requests = watchRequests(page)
  await signIn(page, { returnTo: '/templates' })

  const listed = await page.context().request.get(`${origin}/api/v1/templates?limit=200`)
  expect(listed.status()).toBe(200)
  const platform = (
    (await listed.json()) as { items: { name: string; owner_id: string | null }[] }
  ).items.find((item) => item.owner_id === null)
  test.skip(!platform, 'no Platform Template is configured in this deployment')
  if (!platform) return

  const secretName = `pw-build-secret-${Date.now()}`
  const secretCreated = await page
    .context()
    .request.put(`${origin}/api/v1/secrets/${secretName}`, { data: { value: 'pw-build-secret-value' } })
  expect(secretCreated.status()).toBe(201)

  const templateId = await createTemplateViaApi(page, 'pw-console-base')
  await page.goto(`/templates/${templateId}/versions/new`)
  await expect(page.getByLabel('Dockerfile', { exact: true })).toBeVisible()

  await page.getByLabel('Base (Dockerfile writes FROM)').selectOption(platform.name)
  await expect(
    page.getByText('The platform prepends FROM base to the Dockerfile; write only build steps.'),
  ).toBeVisible()

  // A base is prepended as FROM, so a Dockerfile FROM is rejected before submit.
  await page.getByLabel('Dockerfile', { exact: true }).fill('FROM scratch\nRUN true\n')
  await page.getByRole('button', { name: 'Create version' }).click()
  await expect(page.getByRole('alert')).toContainText(
    'A Dockerfile with a base must not contain FROM; write only build steps',
  )
  await expect(page).toHaveURL(new RegExp(`/templates/${templateId}/versions/new$`))

  // Build Secrets appear only for Dockerfile secret references and select a Secret by id.
  await page.getByLabel('Dockerfile', { exact: true }).fill('RUN true\n')
  await expect(page.getByText('Build Secrets', { exact: true })).toHaveCount(0)
  await page
    .getByLabel('Dockerfile', { exact: true })
    .fill('RUN --mount=type=secret,id=token cat /run/secrets/token > /dev/null\n')
  await expect(page.getByText('Build Secrets', { exact: true })).toBeVisible()
  const secretSelect = page.getByLabel('token', { exact: true })
  await secretSelect.selectOption(secretName)
  await expect(secretSelect).toHaveValue(secretName)

  // Removing the reference removes the section again.
  await page.getByLabel('Dockerfile', { exact: true }).fill('RUN true\n')
  await expect(page.getByText('Build Secrets', { exact: true })).toHaveCount(0)
  await expect(page.getByLabel('token', { exact: true })).toHaveCount(0)

  // Pure steps with a base submit under the new contract.
  const dockerfile =
    'RUN true\nRUN --mount=type=secret,id=token cat /run/secrets/token > /dev/null\n'
  await page.getByLabel('Dockerfile', { exact: true }).fill(dockerfile)
  await page.getByLabel('token', { exact: true }).selectOption(secretName)
  const submitted = page.waitForRequest(
    (request) =>
      request.method() === 'POST' &&
      request.url().endsWith(`/api/v1/templates/${templateId}/versions`),
  )
  await page.getByRole('button', { name: 'Create version' }).click()
  const body = (await submitted).postDataJSON() as {
    build: { dockerfile: string; base?: string; secrets?: Record<string, string> }
  }
  expect(body.build).toEqual({
    dockerfile,
    base: platform.name,
    secrets: { token: secretName },
  })
  await expect(page).toHaveURL(new RegExp(`/templates/${templateId}\\?version=`))

  assertConsoleScope(requests)
})

test('console: import rejects a blank ref before any request, lands on the version, then starts a new one from it', async ({
  page,
}) => {
  const requests = watchRequests(page)
  await signIn(page, { returnTo: '/templates' })
  const templateId = await createTemplateViaApi(page, 'pw-console-import')

  let posts = 0
  page.on('request', (request) => {
    if (request.method() === 'POST' && request.url().endsWith(`/templates/${templateId}/versions`)) {
      posts++
    }
  })

  await page.goto(`/templates/${templateId}/versions/new`)
  await page.getByLabel('Source').selectOption('import')
  await page.getByRole('button', { name: 'Create version' }).click()
  await expect(page.getByRole('alert')).toContainText('Enter an image ref')
  expect(posts).toBe(0)

  // The import itself may fail without registry access; landing on the
  // selected version is what the console owns.
  await page.getByLabel('Image ref').fill(`docker.io/library/busybox@sha256:${'a'.repeat(64)}`)
  await page.getByRole('button', { name: 'Create version' }).click()
  await expect(page).toHaveURL(new RegExp(`/templates/${templateId}\\?version=`))
  expect(posts).toBe(1)
  const versionId = new URL(page.url()).searchParams.get('version')
  await expect(page.getByTestId(`version-state-${versionId}`)).toBeVisible()

  // A new version from this one starts with its request filled in.
  await page.getByTestId(`version-new-from-${versionId}`).click()
  await expect(page).toHaveURL(new RegExp(`/versions/new\\?from=${versionId}`))
  await expect(page.getByLabel('Source')).toHaveValue('import')
  await expect(page.getByLabel('Image ref')).toHaveValue(
    `docker.io/library/busybox@sha256:${'a'.repeat(64)}`,
  )

  assertConsoleScope(requests)
})
