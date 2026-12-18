import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createI18n } from 'vue-i18n'
import zh from '@/i18n/locales/zh'
import PeriodicProbeCard from '../PeriodicProbeCard.vue'

const { get, put, error } = vi.hoisted(() => ({ get: vi.fn(), put: vi.fn(), error: vi.fn() }))
vi.mock('@/api/admin', () => ({ adminAPI: { riskControl: { getPeriodicProbe: get, updatePeriodicProbe: put } } }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError: error, showSuccess: vi.fn() }) }))
const target = { user_id: 12, key_id: 83, group_id: 5 }
const data = { ...target, model: 'claude-haiku-5-5', mode: 'cache', seconds: 300, ready: true, hits: 82, candidates: 108, verified: 26, last_verified: 0 }
async function render() {
  const wrapper = mount(PeriodicProbeCard, { global: { plugins: [createI18n({ legacy: false, locale: 'zh', messages: { zh } })] } })
  await flushPromises()
  return wrapper
}
describe('PeriodicProbeCard', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    get.mockResolvedValue(data)
    put.mockResolvedValue(data)
  })
  it('stays hidden when no target is bound', async () => {
    get.mockResolvedValue(null)
    expect((await render()).find('section').exists()).toBe(false)
  })
  it('only submits the original scope and preserves edits across refresh', async () => {
    const wrapper = await render()
    expect(wrapper.text()).toContain('用户 #12 · 密钥 #83 · 分组 #5')
    expect(wrapper.text()).toContain('82')
    await wrapper.get('select').setValue('observe')
    await wrapper.get('button').trigger('click')
    await flushPromises()
    expect(wrapper.get('select').element.value).toBe('observe')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(put).toHaveBeenCalledWith({ ...target, mode: 'observe', seconds: 300 })
  })
  it('clears only the current scope and keeps the current state on failure', async () => {
    const wrapper = await render()
    put.mockRejectedValueOnce(new Error('mock'))
    await wrapper.findAll('button')[1].trigger('click')
    await flushPromises()
    expect(put).toHaveBeenCalledWith({ ...target, clear: true })
    expect(error).toHaveBeenCalledOnce()
    expect(wrapper.text()).toContain('有可用缓存')
  })
})
