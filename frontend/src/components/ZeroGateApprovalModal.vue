<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { NAlert, NButton, NModal, NProgress, NSpace, NSpin, NTag, useMessage } from 'naive-ui'
import { ApiError, setApprovalHandler, type ZeroGateApprovalPrompt } from '@/api/http'
import {
  cancelZeroGateApproval,
  startZeroGateApproval,
  waitZeroGateApproval,
  type ZeroGateApprovalTicket
} from '@/api/zerogate'

const message = useMessage()

const visible = ref(false)
const creating = ref(false)
const cancelling = ref(false)
const currentPrompt = ref<ZeroGateApprovalPrompt | null>(null)
const ticket = ref<ZeroGateApprovalTicket | null>(null)
const remainingSeconds = ref(0)
const totalSeconds = ref(180)
const errorText = ref('')

let activeResolve: ((token: string) => void) | null = null
let activeReject: ((err: Error) => void) | null = null
let pollAbort: AbortController | null = null
let countdownTimer: number | null = null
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
  if (pollAbort) {
    pollAbort.abort()
    pollAbort = null
  }
}

function resetModalState(): void {
  stopTimersAndPolling()
  visible.value = false
  creating.value = false
  cancelling.value = false
  currentPrompt.value = null
  ticket.value = null
  remainingSeconds.value = 0
  errorText.value = ''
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
    ticket.value = null
    errorText.value = ''
    creating.value = true
    cancelling.value = false
    visible.value = true

    void (async () => {
      try {
        const created = await startZeroGateApproval({
          actionKey: prompt.actionKey,
          method: prompt.method,
          path: prompt.path,
          targetResource: prompt.targetResource
        })
        if (myFlow !== flowToken) return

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
            // 网络抖动时若未超时则稍候重试，超过剩余时间则终止
            if (remainingSeconds.value <= 2) {
              finishFailure('审批等待超时，请重试', 'zerogate_approval_timeout', true)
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
        const msg = e instanceof Error ? e.message : '发起 ZeroGate 审批失败'
        finishFailure(msg, 'zerogate_approval_create_failed', true)
      }
    })()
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
    title="ZeroGate 高危操作审批确认"
  >
    <NSpin :show="creating" description="正在向 ZeroGate 推送审批请求...">
      <div v-if="currentPrompt" class="zg-approval-body">
        <div class="zg-action-header">
          <span class="zg-action-title">{{ currentPrompt.actionTitle }}</span>
          <NTag :type="riskTagType" size="small" :bordered="false">{{ riskLabel }}</NTag>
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
            v-if="ticket?.approvePageUrl"
            secondary
            type="primary"
            @click="handleOpenApprovePage"
          >
            打开 ZeroGate 审批页
          </NButton>
          <NButton :loading="cancelling" @click="handleCancel">取消操作</NButton>
        </NSpace>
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
</style>
