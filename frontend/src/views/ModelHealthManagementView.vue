<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { NTabPane, NTabs } from 'naive-ui'
import PageHeader from '@/components/PageHeader.vue'
import { useAuthStore } from '@/stores/auth'
import ModelHealthView from './ModelHealthView.vue'
import CircuitBreakerTab from './CircuitBreakerTab.vue'
import ConcurrencyMonitorTab from './ConcurrencyMonitorTab.vue'

export type ModelHealthTab = 'health' | 'circuit-breaker' | 'concurrency'

const route = useRoute()
const router = useRouter()
const auth = useAuthStore()

// 熔断监控与实时并发底层依赖 /api/admin/developer/invocations/*，受开发者总开关与 invocations 页签双门控。
const canShowDeveloperHealthTabs = computed(() => {
  const features = auth.status?.features
  if (!features?.developerEnabled) return false
  return features.developerTabs?.invocations ?? true
})

function getTabFromHash(): ModelHealthTab {
  if (!canShowDeveloperHealthTabs.value) {
    return 'health'
  }
  const hash = route.hash.replace(/^#/, '').toLowerCase()
  if (hash === 'circuit-breaker' || hash === 'concurrency') {
    return hash as ModelHealthTab
  }
  // 兼容旧 query.tab
  const queryTab = route.query.tab as string
  if (queryTab === 'circuit-breaker' || queryTab === 'concurrency') {
    return queryTab as ModelHealthTab
  }
  return 'health'
}

const activeTab = ref<ModelHealthTab>(getTabFromHash())

function handleTabChange(value: string): void {
  const candidate = value as ModelHealthTab
  const nextTab: ModelHealthTab =
    !canShowDeveloperHealthTabs.value && candidate !== 'health' ? 'health' : candidate
  activeTab.value = nextTab
  const nextHash = nextTab === 'health' ? '#health' : `#${nextTab}`
  if (route.hash !== nextHash) {
    void router.replace({ hash: nextHash })
  }
}

// 支持浏览器前进/后退，以及从外部/旧地址跳转或功能开关变化时同步当前页签。
watch(() => route.hash, () => {
  activeTab.value = getTabFromHash()
})
watch(() => route.query.tab, () => {
  activeTab.value = getTabFromHash()
})
watch(canShowDeveloperHealthTabs, (allowed) => {
  if (!allowed && activeTab.value !== 'health') {
    activeTab.value = 'health'
    if (route.hash !== '#health') {
      void router.replace({ hash: '#health' })
    }
  } else if (allowed) {
    activeTab.value = getTabFromHash()
  }
})
</script>

<template>
  <div class="page-container model-health-management-page">
    <PageHeader
      title="模型健康"
      subtitle="监控模型健康可用性、实时熔断状态与站点并发负载"
    />

    <NTabs v-model:value="activeTab" type="line" animated @update:value="handleTabChange">
      <NTabPane name="health" tab="模型健康">
        <ModelHealthView embedded />
      </NTabPane>
      <NTabPane v-if="canShowDeveloperHealthTabs" name="circuit-breaker" tab="熔断监控">
        <CircuitBreakerTab />
      </NTabPane>
      <NTabPane v-if="canShowDeveloperHealthTabs" name="concurrency" tab="实时并发">
        <ConcurrencyMonitorTab embedded />
      </NTabPane>
    </NTabs>
  </div>
</template>

<style scoped>
.model-health-management-page {
  min-width: 0;
}
</style>
