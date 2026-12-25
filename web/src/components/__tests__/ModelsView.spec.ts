import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { afterEach, describe, expect, it, vi } from 'vitest'
import ModelsView from '../ModelsView.vue'
import { api, type ReactionModels } from '../../api'

const settings: ReactionModels = {
  url: 'https://example.test/chat',
  textModel: 'text',
  visionModel: '',
  enabled: false,
  hasKey: true,
  fromEnvironment: false,
}

let wrapper: VueWrapper
afterEach(() => {
  wrapper.unmount()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('AI model settings', () => {
  it('saves disabled by default, allows explicit activation and keeps the saved key private', async () => {
    vi.spyOn(api, 'reactionModels').mockResolvedValue(settings)
    const save = vi.spyOn(api, 'saveReactionModels').mockResolvedValue({ ...settings, visionModel: 'vision' })
    wrapper = mount(ModelsView)
    await flushPromises()
    const input = wrapper.get<HTMLInputElement>('[name="apiKey"]')
    expect(input.element.value).toBe('')
    expect(wrapper.get('.primary').attributes('disabled')).toBeDefined()
    await wrapper.get('[name="visionModel"]').setValue('vision')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(save).toHaveBeenCalledWith('', {
      url: settings.url, textModel: 'text', visionModel: 'vision', enabled: false, apiKey: undefined,
    })
    await wrapper.get('[name="enabled"]').setValue(true)
    expect(wrapper.text()).toContain('Save and start analysis')
    expect(wrapper.text()).toContain('may charge')
    await input.setValue('new-key')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(save).toHaveBeenLastCalledWith('', expect.objectContaining({ enabled: true, apiKey: 'new-key' }))
    expect(input.element.value).toBe('')
  })

  it('clears typed credentials on endpoint changes and can explicitly remove a stored key', async () => {
    vi.spyOn(api, 'reactionModels').mockResolvedValue(settings)
    const save = vi.spyOn(api, 'saveReactionModels').mockResolvedValue({ ...settings, hasKey: false })
    wrapper = mount(ModelsView)
    await flushPromises()
    const input = wrapper.get<HTMLInputElement>('[name="apiKey"]')
    await input.setValue('private')
    await wrapper.get('.presets button').trigger('click')
    expect(input.element.value).toBe('')
    expect(wrapper.text()).toContain('Changing the URL removes')
    await wrapper.get('.secondary').trigger('click')
    await wrapper.get('[name="removeKey"]').setValue(true)
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    expect(save).toHaveBeenCalledWith('', expect.objectContaining({ apiKey: '' }))
    expect(wrapper.text()).toContain('Settings saved')
  })

  it('sends an admin token only in the header and surfaces server validation errors', async () => {
    const request = vi.fn()
      .mockResolvedValueOnce(new Response('', { status: 401 }))
      .mockResolvedValueOnce(Response.json(settings))
      .mockResolvedValueOnce(Response.json({ error: 'Invalid endpoint' }, { status: 400 }))
    vi.stubGlobal('fetch', request)
    wrapper = mount(ModelsView)
    await flushPromises()
    await wrapper.get('.unlock input').setValue('admin-key')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    await wrapper.get('[name="textModel"]').setValue('another-model')
    await wrapper.get('form').trigger('submit')
    await flushPromises()
    const [url, init] = request.mock.calls[2]
    expect(url).toBe('/api/admin/reaction-models')
    expect(init.headers.get('X-API-Token')).toBe('admin-key')
    expect(init.body).not.toContain('admin-key')
    expect(init.body).not.toContain('apiKey')
    expect(wrapper.get('[role="alert"]').text()).toBe('Invalid endpoint')
  })
})
