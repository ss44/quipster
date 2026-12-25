<template>
  <SearchResultsHeader
    :query="query"
    :results="results"
    :loading="loading"
    :active-mode="activeMode"
    :automatic="automatic"
    @set-mode="emit('set-mode', $event)"
  />

  <section v-if="!loading && results?.reactionPreview?.length" class="preview">
    <div class="preview-head">
      <h2>Reactions</h2>
      <button type="button" @click="emit('set-mode', 'reactions')">See all reactions →</button>
    </div>
    <div class="preview-grid">
      <HitCard
        v-for="hit in results.reactionPreview"
        :key="`${hit.chunkId}-${hit.cues[0]?.idx}`"
        :hit="hit"
        active-mode="reactions"
        @open-clip="emit('open-clip', $event)"
      />
    </div>
    <h2 v-if="results.hits.length">Dialogue</h2>
  </section>

  <SearchResultsGrid
    :results="results"
    :loading="loading"
    :active-mode="activeMode"
    @open-clip="emit('open-clip', $event)"
  />

  <template v-if="!loading && results">
    <SearchMatches :matches="matches" :reactions="activeMode === 'reactions'" />

    <div v-if="results.totalPages > 1" class="pager">
      <v-pagination
        v-model="page"
        :length="Math.min(results.totalPages, 50)"
        :total-visible="7"
        density="compact"
        active-color="primary"
        variant="text"
      />
    </div>
  </template>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import type { Hit, SearchMode, SearchResponse } from '../../api'
import { summarizeMatches } from '../../lib/search'
import HitCard from './HitCard.vue'
import SearchMatches from './SearchMatches.vue'
import SearchResultsGrid from './SearchResultsGrid.vue'
import SearchResultsHeader from './SearchResultsHeader.vue'

const props = defineProps<{
  query: string
  results: SearchResponse | null
  loading: boolean
  automatic?: boolean
  activeMode: Exclude<SearchMode, ''>
}>()

const emit = defineEmits<{
  (event: 'set-mode', value: SearchMode): void
  (event: 'open-clip', hit: Hit): void
}>()

// Page is owned by the view because it feeds the request; the results
// component only reflects and updates it.
const page = defineModel<number>('page', { required: true })

const matches = computed(() => summarizeMatches(props.results?.hits))
</script>

<style scoped>
.preview {
  margin-bottom: 14px;
}
.preview-head {
  display: flex;
  justify-content: space-between;
  align-items: center;
  margin-bottom: 12px;
}
.preview h2 {
  font-size: 15px;
  font-weight: 600;
}
.preview button {
  color: var(--accent);
  font-size: 13px;
}
.preview-grid {
  display: grid;
  gap: 16px;
  grid-template-columns: repeat(auto-fill, minmax(min(300px, 100%), 1fr));
  margin-bottom: 24px;
}
.pager {
  display: flex;
  justify-content: center;
  margin-top: 26px;
}
</style>
