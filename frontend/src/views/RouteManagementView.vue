<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { NTabPane, NTabs } from 'naive-ui'
import PageHeader from '@/components/PageHeader.vue'
import { useAuthStore } from '@/stores/auth'
import RoutesView from './RoutesView.vue'
import CompatibilityView from './CompatibilityView.vue'
import AccountPoolsView from './AccountPoolsView.vue'

type RouteManagementTab = 'routes' | 'compatibility' | 'pools'

const route = useRoute()
const router = useRouter()
const auth = useAuthStore()

// 号池管理依赖 OAuth 托管账号体系，受 oauthEnabled 门控。
const oauthEnabled = computed(() =>
  Boolean(auth.status?.features?.oauthEnabled ?? auth.status?.features?.codexEnabled ?? false)
)

function getTabFromHash(): RouteManagementTab {
  const hash = route.hash.replace(/^#/, '').toLowerCase()
  if (hash === 'compatibility' || route.query.tab === 'compatibility') {
    return 'compatibility'
  }
  if (oauthEnabled.value && (hash === 'pools' || route.query.tab === 'pools')) {
    return 'pools'
  }
  return 'routes'
}

const activeTab = ref<RouteManagementTab>(getTabFromHash())
const autoOpenPool = ref(oauthEnabled.value && route.query.autoPool === '1')

function consumeAutoOpenPool(): void {
  autoOpenPool.value = false
  if (route.query.autoPool !== undefined) {
    const nextQuery = { ...route.query }
    delete nextQuery.autoPool
    void router.replace({ query: nextQuery, hash: route.hash || '#pools' })
  }
}

function handleTabChange(value: string): void {
  const nextTab: RouteManagementTab =
    value === 'compatibility'
      ? 'compatibility'
      : value === 'pools' && oauthEnabled.value
        ? 'pools'
        : 'routes'
  activeTab.value = nextTab
  const nextHash = nextTab === 'compatibility' ? '#compatibility' : nextTab === 'pools' ? '#pools' : '#routes'
  if (route.hash !== nextHash) {
    void router.replace({ hash: nextHash })
  }
}

// 支持浏览器前进/后退，以及从旧兼容规则集地址进入或功能开关变化时同步当前页签。
watch(() => route.hash, () => {
  activeTab.value = getTabFromHash()
})
watch(() => route.query.tab, () => {
  activeTab.value = getTabFromHash()
})
watch(() => route.query.autoPool, (val) => {
  if (val === '1' && oauthEnabled.value) {
    activeTab.value = 'pools'
    autoOpenPool.value = true
  }
})
watch(oauthEnabled, (enabled) => {
  if (!enabled && activeTab.value === 'pools') {
    activeTab.value = 'routes'
    autoOpenPool.value = false
    if (route.hash !== '#routes') {
      void router.replace({ hash: '#routes' })
    }
  } else if (enabled) {
    activeTab.value = getTabFromHash()
    if (route.query.autoPool === '1') {
      autoOpenPool.value = true
    }
  }
})
</script>

<template>
  <div class="page-container route-management-page">
    <PageHeader title="路由管理" subtitle="统一管理路由规则、号池与兼容规则集" />

    <NTabs v-model:value="activeTab" type="line" animated @update:value="handleTabChange">
      <NTabPane name="routes" tab="路由规则">
        <RoutesView embedded />
      </NTabPane>
      <NTabPane name="compatibility" tab="兼容规则集">
        <CompatibilityView embedded />
      </NTabPane>
      <NTabPane v-if="oauthEnabled" name="pools" tab="号池">
        <AccountPoolsView
          embedded
          :auto-open-generate="autoOpenPool"
          @consumed-auto-open="consumeAutoOpenPool"
        />
      </NTabPane>
    </NTabs>
  </div>
</template>
