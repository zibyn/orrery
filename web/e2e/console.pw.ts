import { expect, type Page, test } from '@playwright/test'

import { assertConsoleScope, origin, signIn, watchRequests } from './harness'

const sandboxIdFrom = (page: Page): string => page.url().split('/').pop()!

async function createReadySandbox(page: Page, name: string, diskMiB?: string): Promise<string> {
  await page.getByRole('link', { name: 'New Sandbox' }).click()
  await expect(page).toHaveURL(/\/sandboxes\/new$/)
  await page.getByLabel('Name').fill(name)
  if (diskMiB !== undefined) await page.getByLabel('Disk limit (MiB)').fill(diskMiB)
  await page.getByRole('button', { name: 'Create Sandbox' }).click()
  await expect(page).toHaveURL(/\/sandboxes\/[0-9a-f-]{36}$/)
  const id = sandboxIdFrom(page)
  await expect(page.getByTestId('sandbox-state')).toHaveText('ready', { timeout: 240_000 })
  return id
}

test('admin signs in, creates a ready Sandbox and deletes it', async ({ page }) => {
  const requests = watchRequests(page)

  await signIn(page)
  await expect(page).toHaveURL(/\/sandboxes$/)

  const name = `pw-console-${Date.now()}`
  await page.getByRole('link', { name: 'New Sandbox' }).click()
  await expect(page).toHaveURL(/\/sandboxes\/new$/)
  await page.getByLabel('Name').fill(name)
  await page.getByRole('button', { name: 'Create Sandbox' }).click()
  await expect(page).toHaveURL(/\/sandboxes\/[0-9a-f-]{36}$/)

  await expect(page.getByTestId('sandbox-state')).toHaveText('ready', { timeout: 240_000 })

  await page.getByRole('button', { name: 'Delete' }).click()
  await page.getByTestId('confirm-action').click()
  await expect(page).toHaveURL(/\/sandboxes$/)
  await expect(page.getByRole('link', { name })).toHaveCount(0, { timeout: 120_000 })

  assertConsoleScope(requests)
})

test('detail separates Sandbox disk usage from node free space and never shows unknown as zero', async ({
  page,
}) => {
  await signIn(page)
  await expect(page).toHaveURL(/\/sandboxes$/)
  const name = `pw-usage-${Date.now()}`
  // 0 is an explicit unlimited request; the deployment default in e2e is also
  // unlimited, so this schedules on any Node. A finite limit needs enforced
  // XFS quotas and is covered by the dedicated XFS scenario.
  const sandboxId = await createReadySandbox(page, name, '0')

  await expect(page.getByTestId('sandbox-disk')).toHaveText('Unlimited')
  await expect(page.getByTestId('usage-freshness')).toHaveText(/fresh|stale/, { timeout: 60_000 })
  // The Sandbox's own used/quota pair and the Node's free space are different
  // numbers with different labels.
  await expect(page.getByTestId('usage-disk-quota')).toHaveText('Unlimited')
  await expect(page.getByTestId('usage-disk-used')).toHaveText(/unavailable|B|KiB|MiB|GiB/)
  await expect(page.getByTestId('usage-node-free')).toHaveText(/B|KiB|MiB|GiB|TiB/)

  await page.getByRole('button', { name: 'Delete' }).click()
  await page.getByTestId('confirm-action').click()
  await expect(page).toHaveURL(/\/sandboxes$/)
  await expect(page.getByRole('link', { name })).toHaveCount(0, { timeout: 120_000 })
  expect(sandboxId).toMatch(/[0-9a-f-]{36}/)
})

test('exec diagnostics distinguish a missing command from a missing working directory and a fix succeeds', async ({
  page,
}) => {
  await signIn(page)
  await expect(page).toHaveURL(/\/sandboxes$/)
  const name = `pw-diagnostics-${Date.now()}`
  const sandboxId = await createReadySandbox(page, name)

  const startExec = async (body: { argv: string[]; cwd?: string }): Promise<string> => {
    const response = await page.context().request.post(`${origin}/api/v1/sandboxes/${sandboxId}/execs`, {
      data: body,
    })
    expect(response.status()).toBe(201)
    return ((await response.json()) as { id: string }).id
  }

  // A missing executable is a start failure with command_not_found.
  const missingCommand = await startExec({ argv: [`e2e-missing-${Date.now()}`] })
  await page.goto(`/sandboxes/${sandboxId}/execs?exec=${missingCommand}`)
  await expect(page.getByTestId('exec-result')).toContainText('start_failed', { timeout: 60_000 })
  await expect(page.getByTestId('exec-diagnostic')).toContainText('Command not found')
  await expect(page.getByTestId('exec-diagnostic')).toContainText('Check the command name')

  // A missing working directory is the same kind of failure with a different
  // reason and a different next step.
  const missingCwd = await startExec({ argv: ['sh', '-c', 'true'], cwd: 'no-such-dir' })
  await page.goto(`/sandboxes/${sandboxId}/execs?exec=${missingCwd}`)
  await expect(page.getByTestId('exec-result')).toContainText('start_failed', { timeout: 60_000 })
  await expect(page.getByTestId('exec-diagnostic')).toContainText('Working directory not found')
  await expect(page.getByTestId('exec-diagnostic')).toContainText('Create the working directory')

  // Correcting the invocation succeeds and leaves no diagnostic.
  const fixed = await startExec({ argv: ['sh', '-c', 'printf fixed'] })
  await page.goto(`/sandboxes/${sandboxId}/execs?exec=${fixed}`)
  await expect(page.getByTestId('exec-result')).toContainText('Finished: exited (exit code 0)', {
    timeout: 60_000,
  })
  await expect(page.getByTestId('exec-diagnostic')).toHaveCount(0)

  await page.goto(`/sandboxes/${sandboxId}`)
  await page.getByRole('button', { name: 'Delete' }).click()
  await page.getByTestId('confirm-action').click()
  await expect(page).toHaveURL(/\/sandboxes$/)
  await expect(page.getByRole('link', { name })).toHaveCount(0, { timeout: 120_000 })
})

test('the console switches between English and Chinese', async ({ page }) => {
  await signIn(page)
  await expect(page.getByRole('link', { name: 'New Sandbox' })).toBeVisible()

  await page.getByRole('group', { name: 'Language' }).getByRole('button', { name: '中文' }).click()
  await expect(page.getByRole('link', { name: '新建沙箱' })).toBeVisible()
  await expect(page.locator('html')).toHaveAttribute('lang', 'zh')

  // The stored choice survives a reload.
  await page.reload()
  await expect(page.getByRole('link', { name: '新建沙箱' })).toBeVisible()

  await page.getByRole('button', { name: 'English' }).click()
  await expect(page.getByRole('link', { name: 'New Sandbox' })).toBeVisible()
  await expect(page.locator('html')).toHaveAttribute('lang', 'en')
})
