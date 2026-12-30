<script setup lang="ts">
import { pineKey } from '@/composables/usePine'
import { computed, provide, defineComponent } from 'vue'
import {
  NConfigProvider,
  NMessageProvider,
  NDialogProvider,
  NLoadingBarProvider,
  zhCN,
  dateZhCN,
  useMessage,
  useLoadingBar
} from 'naive-ui'
import { useTheme } from '@/composables/useTheme'
import { setMessageHandler } from '@/api/http'
import { setRouteLoadingBar } from '@/router'
import ZeroGateApprovalModal from '@/components/ZeroGateApprovalModal.vue'

// 全局 UI 桥：把 naive-ui 的 useMessage 与 useLoadingBar 注入到 http.ts 与路由守卫。
// 必须作为 NMessageProvider / NLoadingBarProvider 的子组件存在。
const MessageBridge = defineComponent({
  name: 'MessageBridge',
  setup() {
    const message = useMessage()
    const loadingBar = useLoadingBar()
    setMessageHandler((type, content) => {
      if (type === 'success') message.success(content)
      else if (type === 'error') message.error(content)
      else message.warning(content)
    })
    setRouteLoadingBar({
      start: () => loadingBar.start(),
      finish: () => loadingBar.finish(),
      error: () => loadingBar.error()
    })
    return () => null
  }
})

const { skin, naiveTheme, themeOverrides } = useTheme()
provide(pineKey, computed(() => skin.value === 'pine'))
</script>

<template>
  <NConfigProvider
    :theme="naiveTheme"
    :theme-overrides="themeOverrides"
    :locale="zhCN"
    :date-locale="dateZhCN"
  >
    <NLoadingBarProvider>
      <NDialogProvider>
        <NMessageProvider>
          <MessageBridge />
          <ZeroGateApprovalModal />
          <RouterView />
        </NMessageProvider>
      </NDialogProvider>
    </NLoadingBarProvider>
  </NConfigProvider>
</template>
