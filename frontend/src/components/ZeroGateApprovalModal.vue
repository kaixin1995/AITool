<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { NAlert, NButton, NDivider, NInput, NModal, NProgress, NQrCode, NSpace, NSpin, NTag, useMessage } from 'naive-ui'
import { ApiError, setApprovalHandler, type ZeroGateApprovalPrompt } from '@/api/http'
import {
  cancelZeroGateApproval,
  pollZeroGateOfflineApproval,
  startZeroGateApproval,
  startZeroGateOfflineApproval,
  submitZeroGateOfflineApproval,
  waitZeroGateApproval,
  type ZeroGateApprovalTicket,
  type ZeroGateOfflineChallenge
} from '@/api/zerogate'

const message = useMessage()

const visible = ref(false)
const mode = ref<'online' | 'offline'>('online')
const creating = ref(false)
const cancelling = ref(false)
const currentPrompt = ref<ZeroGateApprovalPrompt | null>(null)
const ticket = ref<ZeroGateApprovalTicket | null>(null)
const remainingSeconds = ref(0)
const totalSeconds = ref(180)
const errorText = ref('')
const canFallbackOffline = ref(false)

// 离线应急审批状态
const offlineChallenge = ref<ZeroGateOfflineChallenge | null>(null)
const offlineManualCode = ref('')
const offlineSubmitting = ref(false)

let activeResolve: ((token: string) => void) | null = null
let activeReject: ((err: Error) => void) | null = null
let pollAbort: AbortController | null = null
let countdownTimer: number | null = null
let offlinePollTimer: number | null = null
let flowToken = 0

const channelLabels: Record<string, string> = {
  pwa: 'ZeroGate 手机端 / PWA',
  feishu: '飞书卡片',
  telegram: 'Telegram',
  gotify: 'Gotify',
  webpush: 'Web Push',
  fcm: 'FCM 推送'
}

const riskTagType = computed<'error' | 'warning' | 'info'>(() => {
  const r = (currentPrompt.value?.riskLevel || '').toLowerCase()
  if (r === 'critical') return 'error'
  if (r === 'high') return 'warning'
  return 'info'
})

const riskLabel = computed(() => {
  const r = (currentPrompt.value?.riskLevel || '').toLowerCase()
  if (r === 'critical') return '极高危'
  if (r === 'high') return '高危'
  return '普通'
})

const progressPercent = computed(() => {
  if (totalSeconds.value <= 0) return 0
  return Math.max(0, Math.min(100, Math.round((remainingSeconds.value / totalSeconds.value) * 100)))
})

function formatChannel(ch: string): string {
  return channelLabels[ch.toLowerCase()] || ch
}

function stopTimersAndPolling(): void {
  if (countdownTimer !== null) {
    window.clearInterval(countdownTimer)
    countdownTimer = null
  }
  if (offlinePollTimer !== null) {
    window.clearTimeout(offlinePollTimer)
    offlinePollTimer = null
  }
  if (pollAbort) {
    pollAbort.abort()
    pollAbort = null
  }
}

function resetModalState(): void {
  stopTimersAndPolling()
  visible.value = false
  mode.value = 'online'
  creating.value = false
  cancelling.value = false
  currentPrompt.value = null
  ticket.value = null
  offlineChallenge.value = null
  offlineManualCode.value = ''
  offlineSubmitting.value = false
  remainingSeconds.value = 0
  errorText.value = ''
  canFallbackOffline.value = false
}

function finishSuccess(approvalJwt: string): void {
  const resolve = activeResolve
  activeResolve = null
  activeReject = null
  resetModalState()
  resolve?.(approvalJwt)
}

function finishFailure(msg: string, code = 'zerogate_approval_aborted', toast = false): void {
  const reject = activeReject
  activeResolve = null
  activeReject = null
  resetModalState()
  if (toast && msg) {
    message.warning(msg)
  }
  reject?.(new ApiError(msg, code, 428))
}

async function startOnlineFlow(prompt: ZeroGateApprovalPrompt, myFlow: number): Promise<void> {
  stopTimersAndPolling()
  mode.value = 'online'
  ticket.value = null
  offlineChallenge.value = null
  offlineManualCode.value = ''
  errorText.value = ''
  canFallbackOffline.value = false
  creating.value = true

  try {
    const created = await startZeroGateApproval({
      actionKey: prompt.actionKey,
      method: prompt.method,
      path: prompt.path,
      targetResource: prompt.targetResource
    })
    if (myFlow !== flowToken) return

    // ZeroGate v2.8+ 高权缓存直通：命中短期高权缓存时直接放行，无需二次扫码或等待
    if (created.status === 'approved' && created.approvalJwt) {
      message.success(
        created.elevationCached
          ? `ZeroGate 高权缓存已自动放行：${prompt.actionTitle}`
          : `ZeroGate 已批准：${prompt.actionTitle}`
      )
      finishSuccess(created.approvalJwt)
      return
    }

    ticket.value = created
    creating.value = false
    totalSeconds.value = Math.max(30, created.expiresIn || 180)
    remainingSeconds.value = totalSeconds.value

    countdownTimer = window.setInterval(() => {
      if (remainingSeconds.value > 0) {
        remainingSeconds.value--
      }
    }, 1000)

    while (myFlow === flowToken) {
      pollAbort = new AbortController()
      let st
      try {
        st = await waitZeroGateApproval(created.ticketId, 25, pollAbort.signal)
      } catch (e) {
        if (myFlow !== flowToken) return
        // 网络抖动或 ZeroGate 失联：允许用户随时切换离线应急审批
        canFallbackOffline.value = true
        if (remainingSeconds.value <= 2) {
          stopTimersAndPolling()
          errorText.value = '审批等待超时，可重试在线审批或切换手机离线应急审批'
          return
        }
        errorText.value = e instanceof Error ? `轮询暂遇异常（将自动重试）：${e.message}` : '连接波动，正在重试...'
        await new Promise(r => window.setTimeout(r, 1500))
        continue
      }

      if (myFlow !== flowToken) return
      errorText.value = ''
      if (typeof st.remainingSeconds === 'number' && st.remainingSeconds >= 0) {
        remainingSeconds.value = st.remainingSeconds
      }

      if (st.status === 'approved' && st.approvalJwt) {
        message.success(`ZeroGate 已批准：${prompt.actionTitle}`)
        finishSuccess(st.approvalJwt)
        return
      }
      if (st.status === 'rejected') {
        finishFailure('ZeroGate 审批已被拒绝，操作未执行', 'zerogate_approval_rejected', true)
        return
      }
      if (st.status === 'expired') {
        finishFailure('ZeroGate 审批已超时过期，请重新发起', 'zerogate_approval_expired', true)
        return
      }
      if (st.status === 'cancelled' || st.status === 'canceled') {
        finishFailure('ZeroGate 审批已取消，操作未执行', 'zerogate_approval_cancelled', true)
        return
      }
    }
  } catch (e) {
    if (myFlow !== flowToken) return
    creating.value = false
    canFallbackOffline.value = true
    errorText.value = e instanceof Error ? e.message : '发起 ZeroGate 在线审批失败'
  }
}

async function startOfflineApprovalFlow(): Promise<void> {
  const prompt = currentPrompt.value
  if (!prompt) return
  const myFlow = ++flowToken
  stopTimersAndPolling()

  // 若此前存在在线审批单号，静默尝试取消
  const oldTid = ticket.value?.ticketId
  if (oldTid) {
    void cancelZeroGateApproval(oldTid).catch(() => {})
  }

  mode.value = 'offline'
  ticket.value = null
  offlineChallenge.value = null
  offlineManualCode.value = ''
  errorText.value = ''
  creating.value = true

  try {
    const ch = await startZeroGateOfflineApproval({
      actionKey: prompt.actionKey,
      method: prompt.method,
      path: prompt.path,
      targetResource: prompt.targetResource
    })
    if (myFlow !== flowToken) return

    offlineChallenge.value = ch
    creating.value = false
    totalSeconds.value = Math.max(30, ch.expiresIn || 120)
    remainingSeconds.value = totalSeconds.value

    countdownTimer = window.setInterval(() => {
      if (remainingSeconds.value > 0) {
        remainingSeconds.value--
      }
      if (remainingSeconds.value <= 0) {
        stopTimersAndPolling()
      }
    }, 1000)

    const pollOnce = async (): Promise<void> => {
      if (myFlow !== flowToken || !offlineChallenge.value) return
      pollAbort = new AbortController()
      try {
        const res = await pollZeroGateOfflineApproval(
          offlineChallenge.value.cid,
          offlineChallenge.value.pollToken,
          pollAbort.signal
        )
        if (myFlow !== flowToken) return
        if (typeof res.remainingSeconds === 'number' && res.remainingSeconds >= 0) {
          remainingSeconds.value = res.remainingSeconds
        }
        if (res.status === 'verified' && res.approvalToken) {
          const via = res.deviceName ? `（离线设备：${res.deviceName}）` : '（离线应急）'
          message.success(`ZeroGate 已离线批准：${prompt.actionTitle}${via}`)
          finishSuccess(res.approvalToken)
          return
        }
        if (res.status === 'expired') {
          remainingSeconds.value = 0
          stopTimersAndPolling()
          return
        }
      } catch {
        if (myFlow !== flowToken) return
      }
      if (myFlow === flowToken && remainingSeconds.value > 0) {
        offlinePollTimer = window.setTimeout(() => {
          void pollOnce()
        }, 1500)
      }
    }

    offlinePollTimer = window.setTimeout(() => {
      void pollOnce()
    }, 1500)
  } catch (e) {
    if (myFlow !== flowToken) return
    creating.value = false
    errorText.value = e instanceof Error ? e.message : '发起离线应急审批失败'
  }
}

async function handleRetryOnline(): Promise<void> {
  const prompt = currentPrompt.value
  if (!prompt) return
  const myFlow = ++flowToken
  await startOnlineFlow(prompt, myFlow)
}

async function handleSubmitOfflineCode(): Promise<void> {
  const code = offlineManualCode.value.trim()
  const prompt = currentPrompt.value
  if (!code || !prompt) {
    errorText.value = '请先粘贴手机端生成的 zgoff1. 离线回填码'
    return
  }
  errorText.value = ''
  offlineSubmitting.value = true
  try {
    const res = await submitZeroGateOfflineApproval(code, offlineChallenge.value?.pollToken)
    if (res.approvalToken) {
      const via = res.deviceName ? `（离线设备：${res.deviceName}）` : '（离线应急）'
      message.success(`ZeroGate 已离线批准：${prompt.actionTitle}${via}`)
      finishSuccess(res.approvalToken)
      return
    }
    errorText.value = '离线回填码已验证，但未匹配当前审批挑战，请刷新二维码后重试'
  } catch (e) {
    errorText.value = e instanceof Error ? e.message : '离线回填码校验失败'
  } finally {
    offlineSubmitting.value = false
  }
}

async function runApprovalFlow(prompt: ZeroGateApprovalPrompt): Promise<string> {
  // 若已有审批弹窗处于打开状态，阻止并发叠加。
  if (activeResolve || activeReject) {
    throw new ApiError('当前已有正在等待的 ZeroGate 审批单，请先完成或取消', 'zerogate_approval_busy', 428)
  }

  const myFlow = ++flowToken
  return new Promise<string>((resolve, reject) => {
    activeResolve = resolve
    activeReject = reject
    currentPrompt.value = prompt
    cancelling.value = false
    visible.value = true
    void startOnlineFlow(prompt, myFlow)
  })
}

async function handleCancel(): Promise<void> {
  if (cancelling.value) return
  cancelling.value = true
  const tid = ticket.value?.ticketId
  flowToken++
  stopTimersAndPolling()
  if (tid) {
    try {
      await cancelZeroGateApproval(tid)
    } catch {
      // 忽略取消网络异常，确保本地立即释放操作
    }
  }
  finishFailure('已取消 ZeroGate 审批', 'zerogate_approval_cancelled', false)
}

function handleOpenApprovePage(): void {
  const url = ticket.value?.approvePageUrl
  if (url) {
    window.open(url, '_blank', 'noopener,noreferrer')
  }
}

async function handleCopyOfflineUri(): Promise<void> {
  const value = offlineChallenge.value?.qrPayload?.trim()
  if (!value) return
  try {
    await navigator.clipboard.writeText(value)
    message.success('已复制离线挑战串，可粘贴到 ZeroGate 手机端识别')
  } catch {
    message.warning('复制失败，请直接使用手机扫码')
  }
}

onMounted(() => {
  setApprovalHandler(runApprovalFlow)
})

onUnmounted(() => {
  setApprovalHandler(null)
  flowToken++
  stopTimersAndPolling()
})
</script>

<template>
  <NModal
    :show="visible"
    preset="card"
    :mask-closable="false"
    :close-on-esc="false"
    :closable="false"
    style="width: min(480px, calc(100vw - 32px))"
    :title="mode === 'offline' ? 'ZeroGate 离线应急审批确认' : 'ZeroGate 高危操作审批确认'"
  >
    <NSpin :show="creating" :description="mode === 'offline' ? '正在生成离线应急审批二维码...' : '正在向 ZeroGate 推送审批请求...'">
      <div v-if="currentPrompt" class="zg-approval-body">
        <div class="zg-action-header">
          <span class="zg-action-title">{{ currentPrompt.actionTitle }}</span>
          <NSpace :size="6">
            <NTag v-if="mode === 'offline'" type="warning" size="small" :bordered="false">离线应急</NTag>
            <NTag :type="riskTagType" size="small" :bordered="false">{{ riskLabel }}</NTag>
          </NSpace>
        </div>

        <div class="zg-meta-box">
          <div class="zg-meta-row">
            <span class="zg-meta-label">目标资源</span>
            <span class="zg-meta-value">{{ currentPrompt.targetResource || '-' }}</span>
          </div>
          <div class="zg-meta-row">
            <span class="zg-meta-label">请求路径</span>
            <code class="zg-meta-code">{{ currentPrompt.method }} {{ currentPrompt.path }}</code>
          </div>
        </div>

        <template v-if="mode === 'online'">
          <div v-if="ticket?.challengeCode" class="zg-challenge-card">
            <div class="zg-challenge-label">2 位防误触安全核验码</div>
            <div class="zg-challenge-code">{{ ticket.challengeCode }}</div>
            <div class="zg-challenge-tip">请在手机端确认核验码一致后再点批准</div>
          </div>

          <NAlert
            v-if="ticket?.requireBiometric"
            type="warning"
            :show-icon="true"
            class="zg-bio-alert"
          >
            该高危动作已开启生物识别保护，请在 ZeroGate 手机端或控制台完成 Passkey 指纹确认。
          </NAlert>

          <NAlert v-if="errorText" type="error" :show-icon="true" class="zg-bio-alert">
            {{ errorText }}
          </NAlert>

          <div v-if="ticket" class="zg-progress-section">
            <div class="zg-progress-head">
              <span>等待手机端批准...</span>
              <span class="zg-countdown">剩余 {{ remainingSeconds }} 秒</span>
            </div>
            <NProgress
              type="line"
              :percentage="progressPercent"
              :show-indicator="false"
              :height="6"
              status="info"
            />
            <div v-if="ticket.channelsSent?.length" class="zg-channels-row">
              <span class="zg-meta-label">已推送通道：</span>
              <NTag
                v-for="ch in ticket.channelsSent"
                :key="ch"
                size="tiny"
                type="info"
                :bordered="false"
              >
                {{ formatChannel(ch) }}
              </NTag>
            </div>
          </div>

          <NSpace justify="end" class="zg-footer-actions">
            <NButton
              v-if="canFallbackOffline"
              secondary
              type="warning"
              @click="startOfflineApprovalFlow"
            >
              切换手机离线应急审批
            </NButton>
            <NButton
              v-if="!ticket && !creating"
              secondary
              type="primary"
              @click="handleRetryOnline"
            >
              重试在线审批
            </NButton>
            <NButton
              v-if="ticket?.approvePageUrl"
              secondary
              type="primary"
              @click="handleOpenApprovePage"
            >
              打开 ZeroGate 审批页
            </NButton>
            <NButton :loading="cancelling" @click="handleCancel">取消操作</NButton>
          </NSpace>
        </template>

        <template v-else>
          <NAlert type="warning" :show-icon="true" class="zg-bio-alert">
            ZeroGate 失联或保险库锁定时，可用已登记的硬件指纹手机扫码直签完成本次高危确认，恢复在线后将自动补传审计。
          </NAlert>

          <NAlert v-if="errorText" type="error" :show-icon="true" class="zg-bio-alert">
            {{ errorText }}
          </NAlert>

          <template v-if="offlineChallenge">
            <div class="zg-offline-qr-box">
              <div class="zg-offline-qr-frame">
                <NQrCode
                  :value="offlineChallenge.qrPayload"
                  :size="196"
                  :padding="10"
                  type="svg"
                  error-correction-level="L"
                />
              </div>
              <div class="zg-challenge-tip">打开 ZeroGate 手机端扫码并按指纹确认，通过后自动继续执行</div>
              <NButton size="tiny" quaternary type="primary" @click="handleCopyOfflineUri">
                复制离线挑战串（zg-offline://...）
              </NButton>
            </div>

            <div class="zg-progress-section">
              <div class="zg-progress-head">
                <span>{{ remainingSeconds > 0 ? '等待手机离线直签确认...' : '二维码已过期' }}</span>
                <span class="zg-countdown">{{ remainingSeconds > 0 ? `剩余 ${remainingSeconds} 秒` : '已过期' }}</span>
              </div>
              <NProgress
                type="line"
                :percentage="progressPercent"
                :show-indicator="false"
                :height="6"
                :status="remainingSeconds > 0 ? 'warning' : 'error'"
              />
            </div>

            <NDivider style="margin: 2px 0; font-size: 12px">
              内网隔离手机无法直连？粘贴回填码
            </NDivider>

            <NInput
              v-model:value="offlineManualCode"
              type="textarea"
              :autosize="{ minRows: 2, maxRows: 4 }"
              placeholder="粘贴手机端展示的 zgoff1.xxxx 离线回填码"
              :disabled="offlineSubmitting || remainingSeconds <= 0"
            />
          </template>

          <NSpace justify="space-between" align="center" class="zg-footer-actions">
            <NSpace>
              <NButton size="small" secondary @click="handleRetryOnline">返回在线审批</NButton>
              <NButton v-if="offlineChallenge" size="small" secondary @click="startOfflineApprovalFlow">刷新二维码</NButton>
            </NSpace>
            <NSpace>
              <NButton :loading="cancelling" @click="handleCancel">取消操作</NButton>
              <NButton
                v-if="offlineChallenge"
                type="primary"
                :loading="offlineSubmitting"
                :disabled="!offlineManualCode.trim() || remainingSeconds <= 0"
                @click="handleSubmitOfflineCode"
              >
                提交回填码
              </NButton>
            </NSpace>
          </NSpace>
        </template>
      </div>
    </NSpin>
  </NModal>
</template>

<style scoped>
.zg-approval-body {
  display: flex;
  flex-direction: column;
  gap: 14px;
}

.zg-action-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
}

.zg-action-title {
  font-size: 16px;
  font-weight: 700;
  color: var(--text-primary);
}

.zg-meta-box {
  display: flex;
  flex-direction: column;
  gap: 8px;
  padding: 12px 14px;
  border-radius: 10px;
  background: var(--bg-surface-soft, rgba(148, 163, 184, 0.1));
  border: 1px solid var(--border-color-global);
}

.zg-meta-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  font-size: 13px;
}

.zg-meta-label {
  color: var(--text-color-secondary);
  flex-shrink: 0;
}

.zg-meta-value {
  color: var(--text-primary);
  font-weight: 500;
  text-align: right;
  word-break: break-all;
}

.zg-meta-code {
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 12px;
  color: var(--text-primary);
  background: var(--bg-card);
  padding: 2px 6px;
  border-radius: 4px;
  border: 1px solid var(--border-color-global);
  word-break: break-all;
}

.zg-challenge-card {
  text-align: center;
  padding: 14px 16px;
  border-radius: 12px;
  border: 1px dashed var(--primary-color, #2563eb);
  background: rgba(37, 99, 235, 0.06);
}

[data-theme='dark'] .zg-challenge-card {
  background: rgba(59, 130, 246, 0.12);
  border-color: rgba(96, 165, 250, 0.55);
}

.zg-challenge-label {
  font-size: 12px;
  color: var(--text-color-secondary);
}

.zg-challenge-code {
  margin: 4px 0;
  font-size: 34px;
  font-weight: 800;
  letter-spacing: 0.18em;
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  color: var(--primary-color, #2563eb);
}

[data-theme='dark'] .zg-challenge-code {
  color: #93c5fd;
}

.zg-challenge-tip {
  font-size: 12px;
  color: var(--text-color-secondary);
}

.zg-bio-alert {
  margin: 0;
}

.zg-progress-section {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.zg-progress-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  font-size: 13px;
  color: var(--text-primary);
}

.zg-countdown {
  font-variant-numeric: tabular-nums;
  color: var(--text-color-secondary);
}

.zg-channels-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  font-size: 12px;
}

.zg-footer-actions {
  margin-top: 4px;
}

.zg-offline-qr-box {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 8px;
}

.zg-offline-qr-frame {
  padding: 8px;
  border-radius: 12px;
  background: #ffffff;
  border: 1px solid var(--border-color-global);
  display: inline-flex;
}
</style>
