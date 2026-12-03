<script setup lang="ts">
import { useChangeConfirmStore, CHANGE_KIND, CHANGE_DOMAIN } from '@renderer/store/UseChangeConfirmStore'
import { fsmonitorConfirmChange } from '@renderer/apis/http/wrappers/fsmonitor'
import type { ChangeInfo } from '@renderer/store/UseChangeConfirmStore'

const store = useChangeConfirmStore()

/** 是否为"同步路径"类变更（Move/DirMove → sync；Delete → ack） */
function isSyncKind(kind: number): boolean {
  return kind === CHANGE_KIND.Move || kind === CHANGE_KIND.DirMove
}

/** 是否为 backup 域条目（保管清单行；Delete 的接受语义=确认缺失） */
function isBackupDomain(item: ChangeInfo): boolean {
  return item.domain === CHANGE_DOMAIN.Backup
}

/** 处理失败：条目保留在列表内可重新确认，失败原因（后端用户可读消息）进对话框错误横幅 */
function handleFailure(e: unknown) {
  store.setError(e instanceof Error ? e.message : String(e))
}

/** 接受现状：Move/DirMove→sync(同步路径)，Delete→ack(确认缺失/标记失效) */
async function handleAccept(item: ChangeInfo) {
  if (store.batchRunning) return
  store.setLoading(item.id, true)
  try {
    const action = isSyncKind(item.kind) ? 'sync' : 'ack'
    await fsmonitorConfirmChange(item.id, action)
    store.remove(item.id)
  } catch (e: unknown) {
    handleFailure(e)
  } finally {
    store.setLoading(item.id, false)
  }
}

/** 复原：Move/DirMove→restore(文件/目录移回旧路径) */
async function handleRestore(item: ChangeInfo) {
  if (store.batchRunning) return
  store.setLoading(item.id, true)
  try {
    await fsmonitorConfirmChange(item.id, 'restore')
    store.remove(item.id)
  } catch (e: unknown) {
    handleFailure(e)
  } finally {
    store.setLoading(item.id, false)
  }
}

/** 批量：全部接受现状（逐条处理，成功条目移除、失败条目保留，失败原因进横幅）。
 * 失败不中断余条处理；全部结束后失败项仍在列表内，可再次点击重试 */
async function handleAcceptAll() {
  if (store.batchRunning) return
  const items = [...store.list]
  if (items.length === 0) return
  store.batchRunning = true
  store.clearError()
  try {
    for (const item of items) {
      store.setLoading(item.id, true)
      try {
        const action = isSyncKind(item.kind) ? 'sync' : 'ack'
        await fsmonitorConfirmChange(item.id, action)
        store.remove(item.id)
      } catch (e: unknown) {
        handleFailure(e)
      } finally {
        store.setLoading(item.id, false)
      }
    }
  } finally {
    store.batchRunning = false
  }
}

/** 接受按钮文案：backup 域缺失=确认缺失（删清单行），store 域删除=确认删除（置失效），移动类=同步路径 */
function acceptLabel(item: ChangeInfo): string {
  if (isSyncKind(item.kind)) {
    return '同步路径'
  }
  return isBackupDomain(item) ? '确认缺失' : '确认删除'
}

/** 变更描述（路径对比） */
function describe(item: ChangeInfo): string {
  if (isSyncKind(item.kind)) {
    return `${item.fromPath} → ${item.toPath}`
  }
  return item.fromPath
}
</script>

<template>
  <el-dialog
    :model-value="store.visible"
    title="检测到工作目录文件变更，请处理"
    width="640px"
    :close-on-click-modal="false"
    :close-on-press-escape="false"
    :show-close="false"
  >
    <div v-if="store.lastError" class="error-banner">{{ store.lastError }}</div>
    <div class="change-list-wrap">
      <span v-if="store.totalCount > 1" class="remaining-badge">✚{{ store.totalCount - 1 }}</span>
      <div class="change-list">
        <div
          v-for="item in store.list"
          :key="item.id"
          class="change-item"
        >
          <div class="change-item-content">
            <span class="change-item-kind">{{ item.kindName }}</span>
            <span class="change-item-path">{{ describe(item) }}</span>
          </div>
          <el-button-group class="change-item-actions">
            <el-button
              size="small"
              type="primary"
              :loading="store.isLoading(item.id)"
              :disabled="store.batchRunning"
              @click="handleAccept(item)"
            >
              {{ acceptLabel(item) }}
            </el-button>
            <el-button
              v-if="isSyncKind(item.kind)"
              size="small"
              :loading="store.isLoading(item.id)"
              :disabled="store.batchRunning"
              @click="handleRestore(item)"
            >
              复原
            </el-button>
          </el-button-group>
        </div>
      </div>
    </div>
    <template #footer>
      <el-button type="primary" :loading="store.batchRunning" @click="handleAcceptAll">全部接受现状</el-button>
    </template>
  </el-dialog>
</template>

<style scoped>
.error-banner {
  margin-bottom: 10px;
  padding: 8px 12px;
  border: 1px solid var(--app-status-fail-border);
  border-radius: 4px;
  background: var(--app-status-fail-bg);
  color: var(--app-status-fail-text);
  word-break: break-all;
}

.change-list-wrap {
  position: relative;
}

.remaining-badge {
  position: absolute;
  top: -8px;
  right: 0;
  color: var(--app-color-primary);
  font-size: 12px;
  font-weight: 600;
}

.change-list {
  max-height: 360px;
  overflow-x: hidden;
  overflow-y: auto;
}

.change-item {
  display: flex;
  flex-direction: row;
  align-items: center;
  justify-content: space-between;
  padding: 8px 0;
}

.change-item + .change-item {
  border-top: 1px solid var(--app-border-color-lighter);
}

.change-item-content {
  display: flex;
  flex-direction: column;
  flex: 1;
  min-width: 0;
  margin-right: 12px;
}

.change-item-kind {
  font-weight: 500;
  color: var(--app-text-primary);
  margin-bottom: 2px;
}

.change-item-path {
  font-size: 12px;
  color: var(--app-text-secondary);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.change-item-actions {
  flex-shrink: 0;
}
</style>
