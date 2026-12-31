<script setup lang="ts">
import PineMark from '@/components/PineMark.vue'
import { usePine } from '@/composables/usePine'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import {
  NAlert,
  NButton,
  NCard,
  NDivider,
  NForm,
  NFormItem,
  NInput,
  NModal,
  NProgress,
  NQrCode,
  NSpace,
  NSpin,
  useMessage
} from 'naive-ui'
import * as authApi from '@/api/auth'
import { useAuthStore } from '@/stores/auth'

const pine = usePine()
const route = useRoute()
const router = useRouter()
const auth = useAuthStore()
const message = useMessage()

const password = ref('')
const confirmPassword = ref('')
const captchaId = ref('')
const captchaCode = ref('')
const captchaImageUrl = ref('')
const captchaLoading = ref(false)
const submitting = ref(false)
const oidcExchanging = ref(false)
const errorMsg = ref('')

// 是否为首次设置模式（未设密码）。
const isSetupMode = computed(() => auth.status?.hasPassword === false)
// 是否已启用 ZeroGate OIDC 单点登录。
const oidcEnabled = computed(() => !isSetupMode.value && auth.status?.oidcEnabled === true)
// 是否已具备手机离线应急登录条件（本地已缓存已验签且未过期的离线信任包）。
const offlineFallbackReady = computed(() => oidcEnabled.value && auth.status?.offlineFallbackReady === true)
// 是否允许本地密码登录（OIDC 未启用时始终允许）。
const allowLocalLogin = computed(() => isSetupMode.value || !oidcEnabled.value || auth.status?.allowLocalLogin !== false)

// ---- ZeroGate 失联手机离线应急登录弹窗状态 ----
const offlineVisible = ref(false)
const offlineLoading = ref(false)
const offlineSubmitting = ref(false)
const offlineChallenge = ref<authApi.OfflineChallengeResponse | null>(null)
const offlineRemaining = ref(0)
const offlineTotal = ref(120)
const offlineError = ref('')
const offlineManualCode = ref('')
let offlinePollTimer: number | null = null
let offlineCountdownTimer: number | null = null
let offlinePollAbort: AbortController | null = null
let offlineFlowId = 0

const offlineProgress = computed(() => {
  if (offlineTotal.value <= 0) return 0
  return Math.max(0, Math.min(100, Math.round((offlineRemaining.value / offlineTotal.value) * 100)))
})

function stopOfflineTimers(): void {
  if (offlinePollTimer !== null) {
    window.clearTimeout(offlinePollTimer)
    offlinePollTimer = null
  }
  if (offlineCountdownTimer !== null) {
    window.clearInterval(offlineCountdownTimer)
    offlineCountdownTimer = null
  }
  if (offlinePollAbort) {
    offlinePollAbort.abort()
    offlinePollAbort = null
  }
}

function closeOfflineModal(): void {
  offlineFlowId++
  stopOfflineTimers()
  offlineVisible.value = false
  offlineLoading.value = false
  offlineSubmitting.value = false
  offlineChallenge.value = null
  offlineRemaining.value = 0
  offlineError.value = ''
  offlineManualCode.value = ''
}

async function finalizeOfflineLogin(exchangeCode: string, deviceName?: string): Promise<void> {
  offlineFlowId++
  stopOfflineTimers()
  offlineSubmitting.value = true
  try {
    await auth.completeOfflineLogin(exchangeCode)
    offlineVisible.value = false
    const via = deviceName ? `（设备：${deviceName}，会话最长 30 分钟）` : '（会话最长 30 分钟）'
    message.success(`手机离线应急登录成功${via}`)
    await router.replace(returnUrl.value)
  } catch (e) {
    offlineError.value = (e as Error).message || '换取应急会话失败，请重新扫码验证'
  } finally {
    offlineSubmitting.value = false
  }
}

async function startOfflineChallenge(): Promise<void> {
  const myFlow = ++offlineFlowId
  stopOfflineTimers()
  offlineVisible.value = true
  offlineLoading.value = true
  offlineChallenge.value = null
  offlineError.value = ''
  offlineManualCode.value = ''

  try {
    const ch = await authApi.startOfflineLoginChallenge()
    if (myFlow !== offlineFlowId) return
    offlineChallenge.value = ch
    offlineTotal.value = Math.max(30, ch.expiresIn || 120)
    offlineRemaining.value = offlineTotal.value
    offlineLoading.value = false

    offlineCountdownTimer = window.setInterval(() => {
      if (offlineRemaining.value > 0) {
        offlineRemaining.value--
      }
      if (offlineRemaining.value <= 0) {
        stopOfflineTimers()
      }
    }, 1000)

    const pollOnce = async (): Promise<void> => {
      if (myFlow !== offlineFlowId || !offlineChallenge.value) return
      offlinePollAbort = new AbortController()
      try {
        const res = await authApi.pollOfflineLoginChallenge(
          offlineChallenge.value.cid,
          offlineChallenge.value.pollToken,
          offlinePollAbort.signal
        )
        if (myFlow !== offlineFlowId) return
        if (typeof res.remainingSeconds === 'number' && res.remainingSeconds >= 0) {
          offlineRemaining.value = res.remainingSeconds
        }
        if (res.status === 'verified' && res.exchangeCode) {
          await finalizeOfflineLogin(res.exchangeCode, res.deviceName)
          return
        }
        if (res.status === 'expired') {
          offlineRemaining.value = 0
          stopOfflineTimers()
          return
        }
      } catch {
        if (myFlow !== offlineFlowId) return
      }
      if (myFlow === offlineFlowId && offlineRemaining.value > 0) {
        offlinePollTimer = window.setTimeout(() => {
          void pollOnce()
        }, 1500)
      }
    }

    offlinePollTimer = window.setTimeout(() => {
      void pollOnce()
    }, 1500)
  } catch (e) {
    if (myFlow !== offlineFlowId) return
    offlineLoading.value = false
    offlineError.value = (e as Error).message || '生成离线应急挑战失败'
  }
}

async function handleSubmitOfflineCode(): Promise<void> {
  const code = offlineManualCode.value.trim()
  if (!code) {
    offlineError.value = '请先粘贴手机端生成的 zgoff1. 离线回填码'
    return
  }
  offlineError.value = ''
  offlineSubmitting.value = true
  try {
    const res = await authApi.submitOfflineProof(code, offlineChallenge.value?.pollToken)
    if (res.exchangeCode) {
      await finalizeOfflineLogin(res.exchangeCode, res.deviceName)
      return
    }
    offlineError.value = '离线回填码已验证，但未匹配当前浏览器会话，请重新生成二维码后再试'
  } catch (e) {
    offlineError.value = (e as Error).message || '离线回填码校验失败'
  } finally {
    offlineSubmitting.value = false
  }
}

async function handleCopyOfflineUri(): Promise<void> {
  const value = offlineChallenge.value?.qrPayload?.trim()
  if (!value) return
  try {
    await navigator.clipboard.writeText(value)
    message.success('已复制离线挑战串，可粘贴到 ZeroGate 手机端「扫码」页识别')
  } catch {
    message.warning('复制失败，请直接使用手机扫码')
  }
}

onUnmounted(() => {
  offlineFlowId++
  stopOfflineTimers()
})
// 前两次登录失败不要求验证码，服务端返回 captchaRequired === true 时才显示并强制校验。
const captchaRequired = computed(() => !isSetupMode.value && allowLocalLogin.value && auth.status?.captchaRequired === true)

const oidcIssuerHost = computed(() => {
  const raw = auth.status?.zerogateIssuer?.trim()
  if (!raw) return ''
  try {
    return new URL(raw).host
  } catch {
    return raw
  }
})

const returnUrl = computed(() => {
  const r = route.query.returnUrl
  return typeof r === 'string' && r.startsWith('/') && !r.startsWith('//') ? r : '/'
})

function startOidcLogin(): void {
  const target = `/api/auth/oidc/login?returnUrl=${encodeURIComponent(returnUrl.value)}`
  window.location.href = target
}

async function refreshCaptcha(): Promise<void> {
  if (!captchaRequired.value) return
  captchaLoading.value = true
  try {
    const ch = await authApi.getCaptcha()
    captchaId.value = ch.captchaId
    captchaImageUrl.value = ch.imageDataUrl
    captchaCode.value = ''
  } catch (e) {
    errorMsg.value = (e as Error).message || '获取验证码失败'
  } finally {
    captchaLoading.value = false
  }
}

watch(captchaRequired, (required) => {
  if (required && !auth.isAuthenticated() && !captchaId.value && !captchaLoading.value) {
    void refreshCaptcha()
  }
})

onMounted(async () => {
  // 已登录则直接跳走；未登录时始终拉取最新状态，以获取服务端实时的 captchaRequired / OIDC 配置。
  if (auth.isAuthenticated()) {
    router.replace(returnUrl.value)
    return
  }

  const queryOidcCode = typeof route.query.oidcCode === 'string' ? route.query.oidcCode.trim() : ''
  const queryOidcError = typeof route.query.oidcError === 'string' ? route.query.oidcError.trim() : ''
  const forceLocal = route.query.local === '1'
  const wantOffline = route.query.offline === '1'

  if (queryOidcCode) {
    oidcExchanging.value = true
    errorMsg.value = ''
    try {
      await auth.completeOidcLogin(queryOidcCode)
      message.success('ZeroGate 单点登录成功')
      await router.replace(returnUrl.value)
      return
    } catch (e) {
      errorMsg.value = (e as Error).message || 'ZeroGate 登录凭证校验失败，请重试'
      // 清除 URL 中的一次性 oidcCode，避免刷新重复提交
      await router.replace({ path: '/login', query: returnUrl.value !== '/' ? { returnUrl: returnUrl.value } : {} })
    } finally {
      oidcExchanging.value = false
    }
  }

  if (queryOidcError) {
    errorMsg.value = queryOidcError
  }

  try {
    await auth.fetchStatus()
  } catch {
    // 忽略，下方逻辑降级为登录模式。
  }

  if (
    oidcEnabled.value
    && auth.status?.oidcAutoRedirect === true
    && !forceLocal
    && !wantOffline
    && !queryOidcError
    && !queryOidcCode
  ) {
    startOidcLogin()
    return
  }

  if (wantOffline && offlineFallbackReady.value) {
    void startOfflineChallenge()
  }

  if (captchaRequired.value) {
    await refreshCaptcha()
  }
})

async function handleSubmit(): Promise<void> {
  errorMsg.value = ''
  if (!password.value) {
    errorMsg.value = '请输入密码'
    return
  }

  if (isSetupMode.value) {
    if (password.value.length < 6) {
      errorMsg.value = '密码长度至少 6 位'
      return
    }
    if (password.value !== confirmPassword.value) {
      errorMsg.value = '两次输入的密码不一致'
      return
    }
  } else if (captchaRequired.value && !captchaCode.value.trim()) {
    errorMsg.value = '请输入验证码'
    return
  }

  submitting.value = true
  try {
    if (isSetupMode.value) {
      await auth.setup(password.value, confirmPassword.value)
      message.success('密码设置成功')
    } else {
      await auth.login(password.value, captchaId.value || undefined, captchaCode.value.trim() || undefined)
      message.success('登录成功')
    }
    router.replace(returnUrl.value)
  } catch (e) {
    errorMsg.value = (e as Error).message || '操作失败'
    if (!isSetupMode.value) {
      try {
        await auth.fetchStatus()
      } catch {
        // 忽略状态刷新异常
      }
      if (captchaRequired.value) {
        await refreshCaptcha()
      }
    }
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <div class="login-container">
    <div v-if="pine" class="pine-welcome">
      <div class="pine-wordmark"><PineMark />AI Tool</div>
      <h1>智能网关工作台</h1>
      <p>管理站点与模型，配置路由，查看每一次调用。</p>
      <svg class="pine-ridges" viewBox="0 0 480 200" aria-hidden="true">
        <circle cx="355" cy="48" r="31" fill="#fff3c8" />
        <path d="M0 114 Q70 49 183 103 T369 98 T480 76 V200 H0Z" fill="#a6dbff" />
        <path d="M0 140 Q78 182 214 124 T480 135 V200 H0Z" fill="#66aff4" />
        <path v-for="n in 9" :key="n" :transform="'translate(0 ' + n * 5 + ')'" fill="none" d="M0 139 Q90 100 200 144 T480 110" stroke="#f2fbff" opacity=".48" />
      </svg>
    </div>
    <NCard class="login-card" :bordered="false" size="large">
      <NSpin :show="oidcExchanging" description="正在完成 ZeroGate 单点登录验证...">
        <div class="login-header">
          <h2 class="login-title">{{ pine ? (isSetupMode ? '初始化工作台' : '登录工作台') : 'AI Tool 管理后台' }}</h2>
          <p class="login-subtitle">
            {{
              isSetupMode
                ? '首次使用，请设置管理密码'
                : oidcEnabled
                  ? (allowLocalLogin ? '推荐使用 ZeroGate 单点登录，或输入本地管理密码' : '请通过 ZeroGate 统一身份认证登录')
                  : '请输入管理密码登录'
            }}
          </p>
        </div>

        <NAlert v-if="errorMsg" type="error" :show-icon="true" style="margin-bottom: 16px">
          {{ errorMsg }}
        </NAlert>

        <div v-if="oidcEnabled" class="oidc-login-block">
          <NButton
            type="primary"
            block
            size="large"
            :disabled="submitting || oidcExchanging"
            @click="startOidcLogin"
          >
            使用 ZeroGate 单点登录
          </NButton>
          <NButton
            v-if="offlineFallbackReady"
            secondary
            type="warning"
            block
            size="medium"
            :disabled="submitting || oidcExchanging"
            @click="startOfflineChallenge"
          >
            ZeroGate 失联？手机离线应急登录
          </NButton>
          <div v-if="oidcIssuerHost" class="oidc-issuer-caption">
            认证中心：{{ oidcIssuerHost }}
          </div>
        </div>

        <NDivider v-if="oidcEnabled && allowLocalLogin" style="margin: 18px 0 14px; font-size: 12px">
          或使用本地密码（应急通道）
        </NDivider>

        <NForm v-if="allowLocalLogin" @keyup.enter="handleSubmit">
          <NFormItem label="密码">
            <NInput
              v-model:value="password"
              type="password"
              show-password-on="click"
              :placeholder="isSetupMode ? '设置管理密码（至少 6 位）' : '请输入密码'"
            />
          </NFormItem>
          <NFormItem v-if="isSetupMode" label="确认密码">
            <NInput
              v-model:value="confirmPassword"
              type="password"
              show-password-on="click"
              placeholder="再次输入密码"
            />
          </NFormItem>
          <NFormItem v-if="captchaRequired" label="图形验证码">
            <div class="captcha-row">
              <NInput
                v-model:value="captchaCode"
                maxlength="8"
                placeholder="输入右侧字符（不区分大小写）"
              />
              <button
                type="button"
                class="captcha-img-btn"
                title="点击刷新验证码"
                :disabled="captchaLoading"
                @click="refreshCaptcha"
              >
                <img v-if="captchaImageUrl" :src="captchaImageUrl" alt="验证码" class="captcha-img" />
                <span v-else class="captcha-fallback">{{ captchaLoading ? '加载中...' : '刷新验证码' }}</span>
              </button>
            </div>
          </NFormItem>
          <NButton
            :type="oidcEnabled ? 'default' : 'primary'"
            :secondary="oidcEnabled"
            block
            :loading="submitting"
            style="margin-top: 8px"
            @click="handleSubmit"
          >
            {{ isSetupMode ? '设置密码并登录' : '登录' }}
          </NButton>
        </NForm>
      </NSpin>
    </NCard>

    <NModal
      :show="offlineVisible"
      preset="card"
      :mask-closable="false"
      style="width: min(460px, calc(100vw - 32px))"
      title="ZeroGate 失联 · 手机离线应急登录"
      @close="closeOfflineModal"
    >
      <NSpin :show="offlineLoading" description="正在探测 ZeroGate 状态并生成离线挑战...">
        <div class="offline-modal-body">
          <NAlert type="warning" :show-icon="true">
            仅在 ZeroGate 主备节点不可达或保险库密封锁定时可用。离线应急会话固定最长 <strong>30 分钟</strong>，恢复在线后将自动补传审计记录。
          </NAlert>

          <NAlert v-if="offlineError" type="error" :show-icon="true">
            {{ offlineError }}
          </NAlert>

          <template v-if="offlineChallenge">
            <div class="offline-qr-box">
              <div class="offline-qr-frame">
                <NQrCode
                  :value="offlineChallenge.qrPayload"
                  :size="200"
                  :padding="10"
                  type="svg"
                  error-correction-level="L"
                />
              </div>
              <div class="offline-qr-tip">
                请打开 ZeroGate 手机端「扫码」→ 按一次硬件指纹确认，页面将自动放行
              </div>
              <NButton size="tiny" quaternary type="primary" @click="handleCopyOfflineUri">
                复制离线挑战串（zg-offline://...）
              </NButton>
            </div>

            <div class="offline-progress-wrap">
              <div class="offline-progress-head">
                <span>{{ offlineRemaining > 0 ? '等待手机扫码并完成硬件指纹签名...' : '当前二维码已过期' }}</span>
                <span class="offline-countdown">{{ offlineRemaining > 0 ? `剩余 ${offlineRemaining} 秒` : '已过期' }}</span>
              </div>
              <NProgress
                type="line"
                :percentage="offlineProgress"
                :show-indicator="false"
                :height="6"
                :status="offlineRemaining > 0 ? 'warning' : 'error'"
              />
            </div>

            <NDivider style="margin: 4px 0; font-size: 12px">
              隔离内网手机无法直连？粘贴回填码
            </NDivider>

            <div class="offline-manual-box">
              <NInput
                v-model:value="offlineManualCode"
                type="textarea"
                :autosize="{ minRows: 2, maxRows: 4 }"
                placeholder="粘贴手机端展示的 zgoff1.xxxx 离线回填码"
                :disabled="offlineSubmitting || offlineRemaining <= 0"
              />
              <NSpace justify="space-between" align="center">
                <NButton size="small" secondary @click="startOfflineChallenge">刷新二维码</NButton>
                <NSpace>
                  <NButton size="small" @click="closeOfflineModal">关闭</NButton>
                  <NButton
                    size="small"
                    type="primary"
                    :loading="offlineSubmitting"
                    :disabled="!offlineManualCode.trim() || offlineRemaining <= 0"
                    @click="handleSubmitOfflineCode"
                  >
                    提交回填码并登录
                  </NButton>
                </NSpace>
              </NSpace>
            </div>
          </template>

          <NSpace v-else justify="end">
            <NButton v-if="!offlineLoading" secondary type="primary" @click="startOfflineChallenge">重试探测</NButton>
            <NButton @click="closeOfflineModal">关闭</NButton>
          </NSpace>
        </div>
      </NSpin>
    </NModal>
  </div>
</template>

<style scoped>
.login-container {
  height: 100vh;
  display: flex;
  align-items: center;
  justify-content: center;
  background: linear-gradient(135deg, #6C9EFF 0%, #A5B4FC 100%);
}
.login-card {
  width: min(400px, calc(100vw - 32px));
  box-sizing: border-box;
  border-radius: 16px;
  box-shadow: 0 20px 60px rgba(0, 0, 0, 0.15);
}
.login-header {
  text-align: center;
  margin-bottom: 28px;
}
.login-title {
  margin: 0 0 8px;
  font-size: 24px;
  font-weight: 700;
  color: var(--text-primary, #1E293B);
}
.login-subtitle {
  margin: 0;
  color: var(--text-color-secondary);
  font-size: 14px;
}
.captcha-row {
  display: flex;
  align-items: center;
  gap: 10px;
  width: 100%;
}
.captcha-img-btn {
  padding: 0;
  border: 1px solid var(--border-color-global);
  border-radius: 8px;
  background: var(--bg-surface-soft);
  cursor: pointer;
  flex-shrink: 0;
  width: 132px;
  height: 44px;
  display: flex;
  align-items: center;
  justify-content: center;
  overflow: hidden;
}
.captcha-img-btn:hover {
  border-color: var(--primary-color, #6366f1);
}
.captcha-img {
  display: block;
  width: 132px;
  height: 44px;
}
.captcha-fallback {
  font-size: 12px;
  color: var(--text-color-secondary);
}
.oidc-login-block {
  display: flex;
  flex-direction: column;
  gap: 8px;
}
.oidc-issuer-caption {
  text-align: center;
  font-size: 12px;
  color: var(--text-color-secondary);
}
.offline-modal-body {
  display: flex;
  flex-direction: column;
  gap: 14px;
}
.offline-qr-box {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
}
.offline-qr-frame {
  padding: 8px;
  border-radius: 12px;
  background: #ffffff;
  border: 1px solid var(--border-color-global);
  display: inline-flex;
}
.offline-qr-tip {
  font-size: 12px;
  text-align: center;
  color: var(--text-color-secondary);
}
.offline-progress-wrap {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.offline-progress-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  font-size: 12px;
  color: var(--text-primary);
}
.offline-countdown {
  font-variant-numeric: tabular-nums;
  color: var(--text-color-secondary);
}
.offline-manual-box {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
</style>
