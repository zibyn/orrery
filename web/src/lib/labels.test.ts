import { afterEach, describe, expect, it } from 'vitest'

import { ApiError } from '@/api'
import { overwriteGetLocale } from '@/paraglide/runtime'

import {
  causeLabel,
  identityLabel,
  idleStopLabel,
  problemOf,
  reasonAction,
  reasonLabel,
  sandboxDiskLabel,
  stageLabel,
  stateLabel,
} from './labels'

afterEach(() => {
  overwriteGetLocale(() => 'en')
})

describe('stateLabel', () => {
  it('localizes a known state in both languages', () => {
    overwriteGetLocale(() => 'en')
    expect(stateLabel('ready')).toBe('ready')
    overwriteGetLocale(() => 'zh')
    expect(stateLabel('ready')).toBe('就绪')
  })

  it('falls back to the server value for an unknown state', () => {
    overwriteGetLocale(() => 'zh')
    expect(stateLabel('brand_new_state')).toBe('brand_new_state')
  })
})

describe('causeLabel', () => {
  it('localizes the closed cause catalog', () => {
    overwriteGetLocale(() => 'zh')
    expect(causeLabel('timed_out')).toBe('超时')
    expect(causeLabel('build_interrupted')).toBe('构建中断')
    // The Resource cause was renamed; the Volume cause has Chinese copy.
    expect(causeLabel('volume_fetch_failed')).toBe('卷获取失败')
    expect(causeLabel('resource_fetch_failed')).toBe('resource_fetch_failed')
  })
})

describe('startup diagnostics', () => {
  it('labels the whitelisted reasons and a distinct next step in both languages', () => {
    overwriteGetLocale(() => 'en')
    expect(stageLabel('exec_start')).toBe('starting the command')
    expect(reasonLabel('command_not_found')).toBe('Command not found')
    expect(reasonLabel('cwd_not_found')).toBe('Working directory not found')
    expect(reasonAction('command_not_found')).toContain('command name')
    expect(reasonAction('cwd_not_found')).toContain('working directory')
    expect(reasonAction('cwd_not_found')).not.toBe(reasonAction('command_not_found'))

    overwriteGetLocale(() => 'zh')
    expect(stageLabel('exec_start')).toBe('启动命令')
    expect(reasonLabel('command_not_found')).toBe('未找到命令')
    expect(reasonLabel('cwd_not_found')).toBe('工作目录不存在')
    expect(reasonAction('command_not_found')).toContain('命令名称')
    expect(reasonAction('cwd_not_found')).toContain('工作目录')
  })

  it('falls back to the server value and has no action for an unknown reason', () => {
    overwriteGetLocale(() => 'zh')
    expect(stageLabel('brand_new_stage')).toBe('brand_new_stage')
    expect(reasonLabel('brand_new_reason')).toBe('brand_new_reason')
    expect(reasonAction('brand_new_reason')).toBeUndefined()
  })
})

describe('sandboxDiskLabel', () => {
  it('separates an unlimited limit, a finite limit and an older server', () => {
    overwriteGetLocale(() => 'en')
    expect(sandboxDiskLabel(0)).toBe('Unlimited')
    expect(sandboxDiskLabel(64 * 1024 * 1024)).toBe('64.0 MiB')
    expect(sandboxDiskLabel(undefined)).toBe('Not reported by this server')
    overwriteGetLocale(() => 'zh')
    expect(sandboxDiskLabel(0)).toBe('不限')
    expect(sandboxDiskLabel(undefined)).toBe('此服务端未上报')
  })
})

describe('problemOf', () => {
  const error = new ApiError(409, 'conflict', 'the Sandbox is not ready')

  it('keeps the server message in English', () => {
    overwriteGetLocale(() => 'en')
    expect(problemOf(error)).toEqual({ title: 'the Sandbox is not ready' })
  })

  it('shows a localized code title and keeps the detail in Chinese', () => {
    overwriteGetLocale(() => 'zh')
    expect(problemOf(error)).toEqual({
      title: '状态冲突',
      detail: 'the Sandbox is not ready',
    })
  })

  it('falls back to the code when it is not in the catalog', () => {
    overwriteGetLocale(() => 'zh')
    expect(problemOf(new ApiError(418, 'teapot', ''))).toEqual({ title: 'teapot' })
  })
})

describe('idleStopLabel', () => {
  it('reads 0 as off, whole minutes as minutes, the rest as seconds', () => {
    overwriteGetLocale(() => 'en')
    expect(idleStopLabel(0)).toBe('off')
    expect(idleStopLabel(900)).toBe('after 15 min idle')
    expect(idleStopLabel(90)).toBe('after 90 s idle')
  })
})

describe('identityLabel', () => {
  it('tells a Polaris-linked User from a machine User', () => {
    overwriteGetLocale(() => 'en')
    expect(identityLabel({ machine: false })).toBe('Polaris')
    expect(identityLabel({ machine: true })).toBe('Machine')
    overwriteGetLocale(() => 'zh')
    expect(identityLabel({ machine: true })).toBe('机器用户')
  })
})
