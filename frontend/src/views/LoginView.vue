<script setup lang="ts">
import PineMark from '@/components/PineMark.vue'
import { usePine } from '@/composables/usePine'
import { computed, onMounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { NCard, NForm, NFormItem, NInput, NButton, NAlert, NDivider, NSpin, useMessage } from 'naive-ui'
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
// 是否允许本地密码登录（OIDC 未启用时始终允许）。
const allowLocalLogin = computed(() => isSetupMode.value || !oidcEnabled.value || auth.status?.allowLocalLogin !== false)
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
    && !queryOidcError
    && !queryOidcCode
  ) {
    startOidcLogin()
    return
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
</style>
