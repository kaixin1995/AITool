<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { NAlert, NButton, NForm, NFormItem, NInput, NSelect, NSpace, NSpin, NSwitch, useMessage, type SelectOption } from 'naive-ui'
import {
  gatewayError,
  loadDeveloperGatewaySettings,
  saveDeveloperGatewayFields,
  type DeveloperGatewaySettings,
  type RouteOption
} from './developerGatewaySettings'

const message = useMessage()
const loading = ref(false)
const saving = ref(false)
const error = ref('')
const original = ref<DeveloperGatewaySettings | null>(null)
const routeOptions = ref<RouteOption[]>([])

const visionBridgeEnabled = ref(false)
const visionRoute = ref<string | null>(null)
const visionTargetRoutes = ref<string[]>([])
const visionPrompt = ref('')

// 下拉选项自动补齐已保存但当前不在路由列表中的值，避免界面丢失回显。
const visionRouteSelectOptions = computed<SelectOption[]>(() => {
  const opts: SelectOption[] = routeOptions.value.map(o => ({ label: o.label, value: o.value }))
  const cur = (visionRoute.value ?? '').trim()
  if (cur && !opts.some(o => String(o.value ?? '').toLowerCase() === cur.toLowerCase())) {
    opts.unshift({ label: cur, value: cur })
  }
  return opts
})

// 目标纯文本路由选项自动排除已选中的识图模型路由，防止配置成自循环。
const targetRouteSelectOptions = computed<SelectOption[]>(() => {
  const vr = (visionRoute.value ?? '').trim().toLowerCase()
  const opts: SelectOption[] = routeOptions.value
    .filter(o => !vr || o.value.toLowerCase() !== vr)
    .map(o => ({ label: o.label, value: o.value }))
  for (const selected of visionTargetRoutes.value ?? []) {
    const trimmed = selected.trim()
    if (trimmed && trimmed.toLowerCase() !== vr && !opts.some(o => String(o.value ?? '').toLowerCase() === trimmed.toLowerCase())) {
      opts.push({ label: trimmed, value: trimmed })
    }
  }
  return opts
})

async function load() {
  loading.value = true
  error.value = ''
  try {
    const result = await loadDeveloperGatewaySettings()
    original.value = result.settings
    routeOptions.value = result.routeOptions
    visionBridgeEnabled.value = result.settings.visionBridgeEnabled
    visionRoute.value = result.settings.visionRoute || null
    visionTargetRoutes.value = [...result.settings.visionTargetRoutes]
    visionPrompt.value = result.settings.visionPrompt
  } catch (e) {
    error.value = gatewayError(e)
  } finally {
    loading.value = false
  }
}

async function save() {
  if (!original.value) return
  const trimmedVisionRoute = (visionRoute.value ?? '').trim()
  const filteredTargets = (visionTargetRoutes.value ?? [])
    .map(item => item.trim())
    .filter(item => item.length > 0 && item.toLowerCase() !== trimmedVisionRoute.toLowerCase())

  if (visionBridgeEnabled.value && !trimmedVisionRoute) {
    error.value = '启用自动识图时，请先选择一个支持图片的识图模型路由。'
    return
  }

  saving.value = true
  error.value = ''
  try {
    original.value = await saveDeveloperGatewayFields(original.value, {
      visionBridgeEnabled: visionBridgeEnabled.value,
      visionRoute: trimmedVisionRoute,
      visionTargetRoutes: filteredTargets,
      visionPrompt: (visionPrompt.value ?? '').trim()
    })
    visionBridgeEnabled.value = Boolean(original.value.visionBridgeEnabled)
    visionRoute.value = original.value.visionRoute || null
    visionTargetRoutes.value = Array.isArray(original.value.visionTargetRoutes) ? [...original.value.visionTargetRoutes] : []
    visionPrompt.value = original.value.visionPrompt ?? ''
    message.success('自动识图配置已保存')
  } catch (e) {
    error.value = gatewayError(e)
  } finally {
    saving.value = false
  }
}

onMounted(load)
</script>

<template>
  <NSpace vertical :size="16">
    <NAlert type="info">
      为纯文本模型透明补全识图能力：当客户端向下方勾选的纯文本模型发送包含图片的对话请求（兼容 OpenAI / Anthropic / Responses 协议）时，
      网关会自动先将图片交给指定的识图模型转成文字描述并注入原消息，再转发给目标模型。客户端无需配置任何 MCP，同一张图片在多轮对话中自动缓存 30 分钟。
    </NAlert>
    <NAlert v-if="error" type="error">{{ error }}</NAlert>
    <NSpin :show="loading">
      <NForm v-if="original" label-placement="top" :disabled="loading || saving">
        <NFormItem label="启用网关自动识图">
          <NSwitch v-model:value="visionBridgeEnabled" />
        </NFormItem>
        <NFormItem label="识图模型路由">
          <NSelect
            v-model:value="visionRoute"
            filterable
            tag
            clearable
            :options="visionRouteSelectOptions"
            placeholder="选择或输入已配置且支持图片理解的模型路由（例如 gpt-4o、gemini-...）"
          />
        </NFormItem>
        <NFormItem label="需要补全识图能力的纯文本模型路由">
          <NSelect
            v-model:value="visionTargetRoutes"
            multiple
            filterable
            tag
            clearable
            :options="targetRouteSelectOptions"
            placeholder="选择不支持图片的纯文本模型路由；仅命中这些路由且请求含图片时才触发识图"
          />
        </NFormItem>
        <NFormItem label="自定义识图提示词（可选）">
          <NInput
            v-model:value="visionPrompt"
            type="textarea"
            :autosize="{ minRows: 2, maxRows: 5 }"
            placeholder="留空则使用内置默认提示词（要求完整抄录文字、代码、报错信息与界面结构）"
          />
        </NFormItem>
      </NForm>
    </NSpin>
    <NAlert>
      提示：自动识图仅在命中目标纯文本模型且请求携带图片时触发，纯文字对话零额外开销；识图调用会经由上方识图路由转发并正常计入模型用量日志。
    </NAlert>
    <NSpace>
      <NButton type="primary" :disabled="!original || loading" :loading="saving" @click="save">保存自动识图配置</NButton>
      <NButton :disabled="loading || saving" @click="load">重新加载</NButton>
    </NSpace>
  </NSpace>
</template>
