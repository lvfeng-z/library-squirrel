import { toRaw } from 'vue'
import type { TaskProgressDTO } from '@bindings/github.com/library-squirrel/backend/base/model/dto'

type TaskListListener = (ids: ReadonlySet<number>) => void

const listenersByStore = new WeakMap<object, Set<TaskListListener>>()

export function subscribeTaskListUpdates(store: object, listener: TaskListListener): () => void {
  const key = toRaw(store)
  let listeners = listenersByStore.get(key)
  if (!listeners) {
    listeners = new Set()
    listenersByStore.set(key, listeners)
  }
  listeners.add(listener)
  return () => listeners.delete(listener)
}

export function publishTaskListUpdates(store: object, ids: ReadonlySet<number>): void {
  // Pinia 开发工具会为 action 的 this 增加一层代理，订阅按原始 Store 对象查找。
  if (ids.size > 0) listenersByStore.get(toRaw(store))?.forEach((listener) => listener(ids))
}

export function hasTaskListChange(previous: TaskProgressDTO | undefined, next: TaskProgressDTO): boolean {
  return !previous ||
    previous.task?.status !== next.task?.status ||
    previous.total !== next.total ||
    previous.finished !== next.finished
}

export function updateTaskListProgress(
  target: TaskProgressDTO,
  update: { total?: number | null; finished?: number | null }
): boolean {
  let changed = false
  if (update.total != null && target.total !== update.total) {
    target.total = update.total
    changed = true
  }
  if (update.finished != null && target.finished !== update.finished) {
    target.finished = update.finished
    changed = true
  }
  return changed
}
