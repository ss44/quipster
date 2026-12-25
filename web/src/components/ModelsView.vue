<template>
  <div class="page">
    <header>
      <p class="eyebrow">Admin</p>
      <h1 class="page-title">AI models</h1>
      <p class="page-sub">Add transcript or visual analysis to reaction search. Caption and phrase matching always run locally.</p>
    </header>

    <p v-if="error" role="alert">{{ error }}</p>
    <form v-if="locked" class="panel panel-body unlock" @submit.prevent="load">
      <label>
        Quipster admin token
        <input v-model="token" type="password" autocomplete="off" required />
      </label>
      <button class="primary" :disabled="busy">Unlock settings</button>
    </form>
    <template v-else-if="!saved">
      <HazeText v-if="busy" label="Loading model settings" text="Loading your model settings" />
      <button v-else class="secondary" @click="load">Try again</button>
    </template>
    <form v-else @submit.prevent="save">
      <fieldset :disabled="busy">
        <section class="panel">
          <div class="panel-header">
            <h2>Connection</h2>
            <span v-if="saved.fromEnvironment">Using environment settings</span>
          </div>
          <div class="panel-body">
            <label>
              Chat completions URL
              <input v-model.trim="draft.url" name="url" type="url" maxlength="2048" spellcheck="false"
                :required="!!(draft.enabled || draft.textModel || draft.visionModel || key)"
                placeholder="https://your-provider.example/v1/chat/completions" />
            </label>
            <div class="presets">
              <span>Fill in a URL</span>
              <button type="button" @click="draft.url = openRouter">OpenRouter</button>
              <button type="button" @click="draft.url = 'http://localhost:11434/v1/chat/completions'">Local Ollama</button>
            </div>
            <p>Use an OpenAI-compatible endpoint reachable from the worker. In Docker, localhost points to the container.</p>
            <label>
              Provider API key
              <input v-model.trim="key" name="apiKey" type="password" autocomplete="new-password" maxlength="4096"
                :disabled="removeKey" :placeholder="keepKey ? 'Leave blank to keep the current key' : 'Optional for local services'" />
            </label>
            <label v-if="keepKey && !key" class="check">
              <input v-model="removeKey" name="removeKey" type="checkbox" /> Remove the current key when saving
            </label>
            <p v-if="saved.hasKey && !keepKey" class="warning">Changing the URL removes the previous key. Enter a new one if required.</p>
            <p>Keys entered here are stored in the Quipster database. Protect access to the database and its backups.</p>
          </div>
        </section>

        <section class="panel">
          <div class="panel-header">
            <h2>Reaction analysis</h2>
            <span :class="{ enabled: saved.enabled }">{{ saved.enabled ? 'Enabled' : 'Off' }}</span>
          </div>
          <div class="panel-body">
            <label>
              Transcript model
              <input v-model.trim="draft.textModel" name="textModel" maxlength="256" spellcheck="false"
                :placeholder="draft.url === openRouter ? 'meta-llama/llama-3.1-8b-instruct:floor' : 'Text model ID'" />
            </label>
            <p>Reads overlapping windows of timed subtitles. Leave blank to skip this step.</p>
            <label>
              Vision model
              <input v-model.trim="draft.visionModel" name="visionModel" maxlength="256" spellcheck="false"
                :placeholder="draft.url === openRouter ? 'deepseek/deepseek-v4.1-flash-1214:floor' : 'Image-capable model ID'" />
            </label>
            <p>Receives six-frame images of likely reactions. Leave blank to skip video analysis.</p>
            <label class="check">
              <input v-model="draft.enabled" name="enabled" type="checkbox" /> Enable AI analysis for the library
            </label>
            <p v-if="draft.enabled" class="warning">
              Saving starts background analysis of existing and new titles. The provider receives the selected content
              and may charge per request. Changing the endpoint or model can repeat analysis.
            </p>
            <p v-else>With analysis off, saved results remain searchable. Requests already in progress may finish.</p>
          </div>
        </section>
      </fieldset>

      <div class="actions">
        <button class="primary" :disabled="busy || !dirty || missingModel">{{ saveLabel }}</button>
        <button type="button" class="secondary" :disabled="busy || !dirty" @click="reset(saved)">Discard changes</button>
        <span role="status">{{ missingModel ? 'Enter at least one model ID.' : dirty ? 'Unsaved changes' : message }}</span>
      </div>
    </form>
  </div>
</template>

<script setup lang="ts">
import { computed, onMounted, reactive, ref, watch } from 'vue'
import { AdminTokenRequired, api, type ReactionModels } from '../api'
import HazeText from './HazeText.vue'

const openRouter = 'https://openrouter.ai/api/v1/chat/completions'
const saved = ref<ReactionModels>()
const draft = reactive({ url: '', textModel: '', visionModel: '', enabled: false })
const token = ref('')
const key = ref('')
const removeKey = ref(false)
const busy = ref(true)
const locked = ref(false)
const error = ref('')
const message = ref('')
const keepKey = computed(() => saved.value?.hasKey && draft.url === saved.value.url)
const missingModel = computed(() => draft.enabled && !draft.textModel && !draft.visionModel)
const dirty = computed(() => !!key.value || removeKey.value || draft.url !== saved.value?.url ||
  draft.textModel !== saved.value?.textModel || draft.visionModel !== saved.value?.visionModel ||
  draft.enabled !== saved.value?.enabled)
const saveLabel = computed(() => {
  if (busy.value) return 'Saving…'
  if (draft.enabled) return saved.value?.enabled ? 'Save and apply' : 'Save and start analysis'
  return saved.value?.enabled ? 'Save and disable' : 'Save settings'
})

// An unsaved key is tied to the typed endpoint too.
watch(() => draft.url, () => {
  key.value = ''
  removeKey.value = false
}, { flush: 'sync' })

function reset(value: ReactionModels) {
  saved.value = value
  const { url, textModel, visionModel, enabled } = value
  Object.assign(draft, { url, textModel, visionModel, enabled })
  key.value = ''
  removeKey.value = false
  message.value = ''
  error.value = ''
}

async function request(update: boolean) {
  busy.value = true
  error.value = ''
  try {
    const value = update
      ? await api.saveReactionModels(token.value, { ...draft, apiKey: removeKey.value ? '' : key.value || undefined })
      : await api.reactionModels(token.value)
    locked.value = false
    reset(value)
    if (update) message.value = 'Settings saved'
  } catch (err) {
    if (err instanceof AdminTokenRequired) {
      locked.value = true
      key.value = ''
      if (!token.value) return
    }
    error.value = (err as Error).message
  } finally {
    busy.value = false
  }
}

function load() { return request(false) }
function save() { return request(true) }
onMounted(load)
</script>

<style scoped>
.page {
  max-width: 1520px;
  margin: 0 auto;
  padding: 28px 24px 64px;
  font-size: 13px;
}
.page-title { margin: 4px 0; }
header { margin-bottom: 22px; }
fieldset {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  align-items: start;
  gap: 16px;
  border: 0;
  min-width: 0;
}
.panel { min-width: 0; }
.panel-header h2 { font-size: 14px; font-weight: 600; }
.panel-header span, .panel-body p, .presets, .actions span {
  color: var(--muted);
  font-size: 12px;
  line-height: 1.55;
  font-weight: 400;
}
.panel-header .enabled { color: var(--success); }
.panel-body .warning { color: var(--accent); }
.panel-body { display: grid; gap: 9px; }
label { display: grid; gap: 6px; font-weight: 550; }
p + label { margin-top: 10px; }
input:not([type="checkbox"]) {
  padding: 10px 12px;
  min-width: 0;
  width: 100%;
  border: 1px solid var(--border-strong);
  border-radius: var(--radius-sm);
  background: var(--bg);
  color: var(--text);
  font-family: var(--font-mono);
  font-size: 13px;
}
input:focus-visible { outline: 2px solid var(--accent); outline-offset: 1px; }
.check, .presets, .actions { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
input[type="checkbox"] { accent-color: var(--accent); width: 16px; height: 16px; }
.presets button { color: var(--accent); }
.actions { margin-top: 16px; }
.primary, .secondary { padding: 9px 14px; border-radius: var(--radius-sm); font-weight: 600; }
.primary { background: var(--accent); color: #151515; }
.secondary { border: 1px solid var(--border-strong); }
button:disabled { opacity: 0.5; }
.unlock { max-width: 420px; }
[role="alert"] { color: var(--danger); margin-bottom: 16px; }
@media (max-width: 800px) {
  fieldset { grid-template-columns: minmax(0, 1fr); }
  .page { padding: 20px 14px 40px; }
}
</style>
