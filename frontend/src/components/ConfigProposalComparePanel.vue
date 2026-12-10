<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import {
  NAlert,
  NButton,
  NCheckbox,
  NCollapse,
  NCollapseItem,
  NEmpty,
  NPopconfirm,
  NRadioButton,
  NRadioGroup,
  NSpace,
  NTag
} from 'naive-ui'
import type { AiConfigProposalItem, ConfigPatchSnapshot } from '@/api/developer'
import JsonDiffView from '@/components/JsonDiffView.vue'
import {
  formatConfigValueForDisplay,
  isStructuredDiffProposal,
  matchesProposalFilter,
  resolveDefaultSelectedProposalIds,
  scopeLabel,
  scopeTagType,
  severityLabel,
  severityTagType,
  toNormalizedJsonString,
  type ProposalFilterKey
} from '@/views/aiConfigProposalState'

const props = defineProps<{
  proposals: AiConfigProposalItem[]
  configHealthScore?: number | null
  snapshots: ConfigPatchSnapshot[]
  applying?: boolean
  revertingId?: string | null
  hasDiagnosed?: boolean
}>()

const emit = defineEmits<{
  (e: 'apply', selectedIds: string[]): void
  (e: 'revert', snapshotId: string): void
}>()

const filterKey = ref<ProposalFilterKey>('all')
const selectedIds = ref<string[]>([])
const showHistory = ref(false)

watch(
  () => props.proposals,
  (list) => {
    filterKey.value = 'all'
    selectedIds.value = resolveDefaultSelectedProposalIds(list || [])
  },
  { immediate: true }
)

const filteredProposals = computed(() =>
  (props.proposals || []).filter((item) => matchesProposalFilter(item, filterKey.value))
)

const selectedSet = computed(() => new Set(selectedIds.value))
const selectedCount = computed(() =>
  (props.proposals || []).filter((item) => selectedSet.value.has(item.id)).length
)

const latestActiveSnapshot = computed<ConfigPatchSnapshot | null>(
  () => (props.snapshots || []).find((s) => !s.revertedAt) ?? null
)

const scopeCounts = computed(() => {
  const list = props.proposals || []
  return {
    all: list.length,
    system_settings: list.filter((x) => x.targetScope === 'system_settings').length,
    site: list.filter((x) => x.targetScope === 'site').length,
    model_group: list.filter((x) => x.targetScope === 'model' || x.targetScope === 'model_mapping').length,
    compatibility_rules: list.filter((x) => x.targetScope === 'compatibility_rules').length
  }
})

function toggleSelection(id: string, checked: boolean): void {
  const next = new Set(selectedIds.value)
  if (checked) next.add(id)
  else next.delete(id)
  selectedIds.value = [...next]
}

function selectAll(): void {
  selectedIds.value = (props.proposals || []).map((x) => x.id)
}

function selectRecommended(): void {
  selectedIds.value = resolveDefaultSelectedProposalIds(props.proposals || [])
}

function clearSelection(): void {
  selectedIds.value = []
}

function formatTime(val: string | null | undefined): string {
  if (!val) return '-'
  return new Date(val).toLocaleString('zh-CN')
}

function healthScoreType(score: number): 'success' | 'warning' | 'error' {
  if (score >= 85) return 'success'
  if (score >= 65) return 'warning'
  return 'error'
}

function handleConfirmApply(): void {
  if (selectedCount.value === 0) return
  emit('apply', [...selectedIds.value])
}
</script>

<template>
  <div class="proposal-panel">
    <!-- 顶部快照回退保护栏 -->
    <div v-if="snapshots.length > 0" class="snapshot-guard-card">
      <div class="snapshot-guard-head">
        <div class="snapshot-guard-info">
          <span class="snapshot-guard-title">🛡️ 配置安全快照</span>
          <template v-if="latestActiveSnapshot">
            <span class="snapshot-guard-desc">
              最近一次已替换 <strong>{{ latestActiveSnapshot.changes.length }}</strong> 项配置（{{ formatTime(latestActiveSnapshot.createdAt) }}）
            </span>
          </template>
          <template v-else>
            <span class="snapshot-guard-desc">
              已有 {{ snapshots.length }} 条历史替换记录（均已回退）
            </span>
          </template>
        </div>

        <NSpace :size="8" align="center">
          <NPopconfirm
            v-if="latestActiveSnapshot"
            @positive-click="emit('revert', latestActiveSnapshot.snapshotId)"
          >
            <template #trigger>
              <NButton
                size="tiny"
                type="warning"
                secondary
                :loading="revertingId === latestActiveSnapshot.snapshotId"
              >
                ↩️ 一键回退最近替换
              </NButton>
            </template>
            确认将这 {{ latestActiveSnapshot.changes.length }} 项配置立即回退到替换前状态并热生效吗？
          </NPopconfirm>

          <NButton size="tiny" quaternary @click="showHistory = !showHistory">
            {{ showHistory ? '收起历史' : `替换历史 (${snapshots.length})` }}
          </NButton>
        </NSpace>
      </div>

      <div v-if="showHistory" class="snapshot-history-list">
        <div
          v-for="snap in snapshots"
          :key="snap.snapshotId"
          class="snapshot-history-item"
        >
          <div class="snapshot-history-top">
            <div class="snapshot-history-meta">
              <NTag size="tiny" :type="snap.revertedAt ? 'default' : 'success'" round>
                {{ snap.revertedAt ? '已回退' : '已生效' }}
              </NTag>
              <strong class="snapshot-summary">{{ snap.summary }}</strong>
              <span class="snapshot-time">{{ formatTime(snap.createdAt) }}</span>
            </div>
            <NPopconfirm
              v-if="!snap.revertedAt"
              @positive-click="emit('revert', snap.snapshotId)"
            >
              <template #trigger>
                <NButton
                  size="tiny"
                  type="warning"
                  ghost
                  :loading="revertingId === snap.snapshotId"
                >
                  回退此快照
                </NButton>
              </template>
              确定回退到本次替换前的配置状态吗？
            </NPopconfirm>
          </div>
          <div class="snapshot-changes-mini">
            <div
              v-for="(ch, idx) in snap.changes"
              :key="idx"
              class="snapshot-change-line"
            >
              <span class="snapshot-change-target">{{ ch.targetName }} · {{ ch.fieldLabel }}</span>
              <code class="snapshot-val-old">{{ formatConfigValueForDisplay(ch.fieldKey, ch.beforeValue) }}</code>
              <span class="snapshot-arrow">➔</span>
              <code class="snapshot-val-new">{{ formatConfigValueForDisplay(ch.fieldKey, ch.afterValue) }}</code>
            </div>
          </div>
        </div>
      </div>
    </div>

    <!-- 方案头部与筛选工具栏 -->
    <template v-if="hasDiagnosed">
      <div class="proposal-toolbar">
        <div class="proposal-toolbar-left">
          <span class="proposal-heading">⚖️ 配置替换对比方案</span>
          <NTag
            v-if="typeof configHealthScore === 'number'"
            :type="healthScoreType(configHealthScore)"
            size="small"
            round
          >
            当前配置评分: {{ configHealthScore }} / 100
          </NTag>
          <NTag v-if="proposals.length > 0" type="info" size="small" :bordered="false">
            共 {{ proposals.length }} 项建议 · 已选 {{ selectedCount }} 项
          </NTag>
        </div>

        <div v-if="proposals.length > 0" class="proposal-quick-actions">
          <NButton size="tiny" quaternary @click="selectAll">全选</NButton>
          <NButton size="tiny" quaternary @click="selectRecommended">仅选推荐</NButton>
          <NButton size="tiny" quaternary @click="clearSelection">清空</NButton>
        </div>
      </div>

      <div v-if="proposals.length > 0" class="proposal-filter-bar">
        <NRadioGroup v-model:value="filterKey" size="small">
          <NRadioButton value="all">全部 ({{ scopeCounts.all }})</NRadioButton>
          <NRadioButton v-if="scopeCounts.system_settings > 0" value="system_settings">
            全局代理 ({{ scopeCounts.system_settings }})
          </NRadioButton>
          <NRadioButton v-if="scopeCounts.site > 0" value="site">
            上游站点 ({{ scopeCounts.site }})
          </NRadioButton>
          <NRadioButton v-if="scopeCounts.model_group > 0" value="model_group">
            模型/映射 ({{ scopeCounts.model_group }})
          </NRadioButton>
          <NRadioButton v-if="scopeCounts.compatibility_rules > 0" value="compatibility_rules">
            兼容规则 ({{ scopeCounts.compatibility_rules }})
          </NRadioButton>
        </NRadioGroup>
      </div>

      <!-- 无配置改动建议提示 -->
      <NAlert
        v-if="proposals.length === 0"
        type="success"
        :show-icon="true"
        title="当前系统与关联配置评估良好"
      >
        AI 结合本次抓包/调用现场及当前配置评估后，暂未发现必须修改的配置项（或无需更改现有系统参数）。
      </NAlert>

      <!-- 左右对称对比卡片列表 -->
      <div v-else class="proposal-cards">
        <NEmpty v-if="filteredProposals.length === 0" description="当前分类下无配置建议" />

        <div
          v-for="item in filteredProposals"
          :key="item.id"
          class="proposal-card"
          :class="{ 'proposal-card-selected': selectedSet.has(item.id) }"
        >
          <!-- 卡片顶栏 -->
          <div class="proposal-card-head">
            <div class="proposal-card-title-row">
              <NCheckbox
                :checked="selectedSet.has(item.id)"
                @update:checked="(checked) => toggleSelection(item.id, checked)"
              />
              <NTag :type="scopeTagType(item.targetScope)" size="small" :bordered="false">
                {{ scopeLabel(item.targetScope) }}
              </NTag>
              <span class="proposal-field-label">{{ item.fieldLabel }}</span>
              <code class="proposal-field-key">{{ item.fieldKey }}</code>
            </div>

            <div class="proposal-card-badges">
              <NTag size="tiny" secondary>{{ item.targetName }}</NTag>
              <NTag :type="severityTagType(item.severity)" size="tiny" round>
                {{ severityLabel(item.severity) }}
              </NTag>
            </div>
          </div>

          <!-- 左右 1:1 对比主体 -->
          <div class="compare-grid">
            <!-- 左栏：当前配置 (Before) -->
            <div class="compare-pane compare-pane-before">
              <div class="compare-pane-header">
                <span class="pane-badge pane-badge-before">当前配置 (Before)</span>
              </div>
              <pre class="value-code value-code-before">{{ formatConfigValueForDisplay(item.fieldKey, item.currentValue) }}</pre>
              <div class="tradeoff-block">
                <div class="tradeoff-title tradeoff-title-drawback">📌 当前短板 / 存在问题</div>
                <p class="drawback-text">{{ item.currentDrawback }}</p>
              </div>
            </div>

            <!-- 右栏：建议替换 (After) -->
            <div class="compare-pane compare-pane-after">
              <div class="compare-pane-header">
                <span class="pane-badge pane-badge-after">AI 建议替换 (After)</span>
              </div>
              <pre class="value-code value-code-after">{{ formatConfigValueForDisplay(item.fieldKey, item.proposedValue) }}</pre>

              <div class="tradeoff-block">
                <div class="tradeoff-title tradeoff-title-pro">✅ 优点 / 预期收益</div>
                <ul class="tradeoff-list">
                  <li v-for="(pro, idx) in item.pros" :key="idx">{{ pro }}</li>
                </ul>
              </div>

              <div class="tradeoff-block">
                <div class="tradeoff-title tradeoff-title-con">⚠️ 缺点 / 权衡代价</div>
                <ul class="tradeoff-list">
                  <li v-for="(con, idx) in item.cons" :key="idx">{{ con }}</li>
                </ul>
              </div>
            </div>
          </div>

          <!-- 复杂 JSON / 规则集结构化 Diff 展开 -->
          <div v-if="isStructuredDiffProposal(item)" class="structured-diff-wrap">
            <NCollapse>
              <NCollapseItem title="查看结构化 JSON 精细差异对比" name="json-diff">
                <JsonDiffView
                  :before="toNormalizedJsonString(item.currentValue)"
                  :after="toNormalizedJsonString(item.proposedValue)"
                />
              </NCollapseItem>
            </NCollapse>
          </div>
        </div>
      </div>

      <!-- 底部一键替换栏 -->
      <div v-if="proposals.length > 0" class="proposal-apply-bar">
        <div class="apply-bar-hint">
          已勾选 <strong>{{ selectedCount }}</strong> / {{ proposals.length }} 项 · 替换前自动保存快照，支持随时一键回退
        </div>
        <NPopconfirm
          :disabled="selectedCount === 0 || applying"
          @positive-click="handleConfirmApply"
        >
          <template #trigger>
            <NButton
              type="primary"
              :disabled="selectedCount === 0"
              :loading="applying"
            >
              ⚡ 一键替换已选配置 ({{ selectedCount }} 项)
            </NButton>
          </template>
          确认在单个事务中原子替换所选的 {{ selectedCount }} 项配置并立即热生效吗？替换前会自动保存原配置快照供随时回退。
        </NPopconfirm>
      </div>
    </template>
  </div>
</template>

<style scoped>
.proposal-panel {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.snapshot-guard-card {
  padding: 10px 12px;
  border-radius: 8px;
  border: 1px solid rgba(245, 158, 11, 0.35);
  background: rgba(245, 158, 11, 0.06);
  display: flex;
  flex-direction: column;
  gap: 10px;
}

[data-theme='dark'] .snapshot-guard-card {
  background: rgba(245, 158, 11, 0.1);
  border-color: rgba(245, 158, 11, 0.32);
}

.snapshot-guard-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
}

.snapshot-guard-info {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
  font-size: 12px;
}

.snapshot-guard-title {
  font-weight: 700;
  color: #b45309;
}

[data-theme='dark'] .snapshot-guard-title {
  color: #fbbf24;
}

.snapshot-guard-desc {
  color: var(--text-primary, #334155);
}

.snapshot-history-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
  border-top: 1px dashed rgba(148, 163, 184, 0.4);
  padding-top: 8px;
  max-height: 220px;
  overflow-y: auto;
}

.snapshot-history-item {
  padding: 8px 10px;
  border-radius: 6px;
  background: var(--bg-card, #ffffff);
  border: 1px solid var(--border-color-global, #e2e8f0);
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.snapshot-history-top {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
}

.snapshot-history-meta {
  display: flex;
  align-items: center;
  gap: 6px;
  font-size: 12px;
  flex-wrap: wrap;
}

.snapshot-summary {
  color: var(--text-primary, #1e293b);
}

.snapshot-time {
  color: var(--text-color-secondary, #64748b);
  font-size: 11px;
}

.snapshot-changes-mini {
  display: flex;
  flex-direction: column;
  gap: 3px;
  font-size: 11px;
}

.snapshot-change-line {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}

.snapshot-change-target {
  color: var(--text-color-secondary, #64748b);
}

.snapshot-val-old,
.snapshot-val-new {
  padding: 1px 5px;
  border-radius: 3px;
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  max-width: 240px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.snapshot-val-old {
  background: rgba(239, 68, 68, 0.1);
  color: #b91c1c;
}

.snapshot-val-new {
  background: rgba(16, 185, 129, 0.12);
  color: #047857;
}

[data-theme='dark'] .snapshot-val-old {
  color: #fca5a5;
}

[data-theme='dark'] .snapshot-val-new {
  color: #6ee7b7;
}

.snapshot-arrow {
  color: var(--text-color-secondary, #94a3b8);
}

.proposal-toolbar {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 10px;
  flex-wrap: wrap;
}

.proposal-toolbar-left {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.proposal-heading {
  font-size: 13px;
  font-weight: 700;
  color: var(--text-primary, #1e293b);
}

.proposal-quick-actions {
  display: flex;
  align-items: center;
  gap: 4px;
}

.proposal-filter-bar {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
}

.proposal-cards {
  display: flex;
  flex-direction: column;
  gap: 12px;
}

.proposal-card {
  border-radius: 10px;
  border: 1px solid var(--border-color-global, #e2e8f0);
  background: var(--bg-card, #ffffff);
  padding: 12px;
  display: flex;
  flex-direction: column;
  gap: 10px;
  transition: border-color 0.18s ease, box-shadow 0.18s ease;
}

.proposal-card-selected {
  border-color: rgba(16, 185, 129, 0.55);
  box-shadow: 0 0 0 1px rgba(16, 185, 129, 0.2);
}

.proposal-card-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  flex-wrap: wrap;
}

.proposal-card-title-row {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}

.proposal-field-label {
  font-size: 13px;
  font-weight: 700;
  color: var(--text-primary, #0f172a);
}

.proposal-field-key {
  font-size: 11px;
  padding: 1px 6px;
  border-radius: 4px;
  background: rgba(148, 163, 184, 0.16);
  color: var(--text-color-secondary, #475569);
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
}

.proposal-card-badges {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}

.compare-grid {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 1fr);
  gap: 12px;
}

@media (max-width: 640px) {
  .compare-grid {
    grid-template-columns: minmax(0, 1fr);
  }
}

.compare-pane {
  border-radius: 8px;
  padding: 10px;
  display: flex;
  flex-direction: column;
  gap: 8px;
  min-width: 0;
}

.compare-pane-before {
  background: rgba(239, 68, 68, 0.04);
  border: 1px solid rgba(239, 68, 68, 0.2);
}

.compare-pane-after {
  background: rgba(16, 185, 129, 0.05);
  border: 1px solid rgba(16, 185, 129, 0.28);
}

[data-theme='dark'] .compare-pane-before {
  background: rgba(239, 68, 68, 0.09);
  border-color: rgba(239, 68, 68, 0.28);
}

[data-theme='dark'] .compare-pane-after {
  background: rgba(16, 185, 129, 0.1);
  border-color: rgba(16, 185, 129, 0.34);
}

.compare-pane-header {
  display: flex;
  align-items: center;
  justify-content: space-between;
}

.pane-badge {
  font-size: 11px;
  font-weight: 700;
  padding: 2px 7px;
  border-radius: 4px;
}

.pane-badge-before {
  background: rgba(239, 68, 68, 0.12);
  color: #b91c1c;
}

.pane-badge-after {
  background: rgba(16, 185, 129, 0.16);
  color: #047857;
}

[data-theme='dark'] .pane-badge-before {
  color: #fca5a5;
}

[data-theme='dark'] .pane-badge-after {
  color: #6ee7b7;
}

.value-code {
  margin: 0;
  padding: 8px 10px;
  border-radius: 6px;
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  font-size: 12px;
  line-height: 1.5;
  white-space: pre-wrap;
  word-break: break-word;
  max-height: 150px;
  overflow-y: auto;
}

.value-code-before {
  background: rgba(15, 23, 42, 0.05);
  color: #991b1b;
}

.value-code-after {
  background: rgba(16, 185, 129, 0.1);
  color: #065f46;
  font-weight: 600;
}

[data-theme='dark'] .value-code-before {
  background: rgba(0, 0, 0, 0.28);
  color: #fecaca;
}

[data-theme='dark'] .value-code-after {
  background: rgba(6, 78, 59, 0.35);
  color: #a7f3d0;
}

.tradeoff-block {
  display: flex;
  flex-direction: column;
  gap: 3px;
}

.tradeoff-title {
  font-size: 11px;
  font-weight: 700;
}

.tradeoff-title-drawback {
  color: #b91c1c;
}

.tradeoff-title-pro {
  color: #047857;
}

.tradeoff-title-con {
  color: #b45309;
}

[data-theme='dark'] .tradeoff-title-drawback {
  color: #fca5a5;
}

[data-theme='dark'] .tradeoff-title-pro {
  color: #6ee7b7;
}

[data-theme='dark'] .tradeoff-title-con {
  color: #fcd34d;
}

.drawback-text {
  margin: 0;
  font-size: 12px;
  line-height: 1.55;
  color: var(--text-primary, #334155);
}

.tradeoff-list {
  margin: 0;
  padding-left: 16px;
  font-size: 12px;
  line-height: 1.55;
  color: var(--text-primary, #334155);
}

.tradeoff-list li + li {
  margin-top: 2px;
}

.structured-diff-wrap {
  border-top: 1px dashed var(--border-color-global, #e2e8f0);
  padding-top: 6px;
}

.proposal-apply-bar {
  position: sticky;
  bottom: 0;
  z-index: 4;
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
  padding: 10px 12px;
  border-radius: 8px;
  border: 1px solid rgba(16, 185, 129, 0.35);
  background: var(--bg-card, #ffffff);
  box-shadow: 0 -2px 12px rgba(15, 23, 42, 0.08);
}

.apply-bar-hint {
  font-size: 12px;
  color: var(--text-color-secondary, #475569);
}

[data-theme='dark'] .apply-bar-hint {
  color: #cbd5e1;
}
</style>
