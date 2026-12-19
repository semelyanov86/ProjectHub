import { computed, ref, shallowRef, triggerRef } from 'vue';
import { defineStore } from 'pinia';
import { backend, DirectoryState, GitState } from '@/services/backend';
import type { ProjectInspection } from '@/services/backend';
import { errorMessage } from '@/lib/errors';
import { useNotificationsStore } from './notifications';
import { useProjectsStore } from './projects';

/** Projects inspected per backend call (the backend caps a call at 64). */
export const INSPECT_BATCH_SIZE = 24;
/** Git data older than this is refreshed when the window regains focus. */
export const STALE_AFTER_MS = 60_000;

interface Entry {
  inspection: ProjectInspection;
  /** Start order of the request that produced the inspection. */
  seq: number;
}

/**
 * Live directory and Git state per project. Loaded asynchronously in batches
 * so the UI renders immediately; never polled — refreshed on startup, on
 * explicit request, after catalog changes, and on focus when stale.
 *
 * Results are kept in a Map (any valid project ID is a safe key, including
 * names such as "constructor") and are only used while they describe the
 * project's current path. A response is applied only if its request started
 * after the one that produced the stored result for the same ID and path, so
 * a slow full refresh never overwrites a newer targeted one.
 */
export const useGitStore = defineStore('git', () => {
  const projectsStore = useProjectsStore();
  const notifications = useNotificationsStore();

  const entries = shallowRef(new Map<string, Entry>());
  const refreshing = ref(false);
  const lastRefreshAt = ref(0);

  let requestSeq = 0;
  let fullRefresh: Promise<void> | null = null;
  let fullRefreshQueued = false;

  /** The inspection of the project's current path, if any. */
  function get(id: string): ProjectInspection | undefined {
    const entry = entries.value.get(id);
    if (!entry) return undefined;
    const project = projectsStore.byId(id);
    return project && project.path === entry.inspection.path ? entry.inspection : undefined;
  }

  const gitUnavailable = computed(() =>
    projectsStore.projects.some((p) => get(p.id)?.git.state === GitState.StateUnavailable),
  );

  function isMissing(id: string): boolean {
    const directory = get(id)?.directory;
    return directory !== undefined && directory !== DirectoryState.DirectoryPresent;
  }

  /** Visible projects first, so what the user sees resolves first. */
  function orderedIds(): string[] {
    const visibleIds = projectsStore.visible.map((p) => p.id);
    const seen = new Set(visibleIds);
    return [
      ...visibleIds,
      ...projectsStore.projects.map((p) => p.id).filter((id) => !seen.has(id)),
    ];
  }

  /** Drops results of removed projects and of paths that changed. */
  function prune(): void {
    let changed = false;
    for (const [id, entry] of entries.value) {
      if (projectsStore.byId(id)?.path !== entry.inspection.path) {
        entries.value.delete(id);
        changed = true;
      }
    }
    if (changed) triggerRef(entries);
  }

  function apply(results: readonly ProjectInspection[], seq: number): void {
    let changed = false;
    for (const result of results) {
      const project = projectsStore.byId(result.projectId);
      // Discard results for projects removed or moved while the call ran.
      if (!project || project.path !== result.path) continue;
      const current = entries.value.get(result.projectId);
      if (current && current.inspection.path === result.path && current.seq > seq) continue;
      entries.value.set(result.projectId, { inspection: result, seq });
      changed = true;
    }
    if (changed) triggerRef(entries);
  }

  async function inspect(ids: readonly string[]): Promise<boolean> {
    for (let start = 0; start < ids.length; start += INSPECT_BATCH_SIZE) {
      const batch = ids.slice(start, start + INSPECT_BATCH_SIZE);
      const seq = ++requestSeq;
      let results: ProjectInspection[];
      try {
        results = await backend.inspectProjects(batch);
      } catch (err) {
        notifications.error('Could not refresh project status', errorMessage(err));
        return false;
      }
      apply(results, seq);
    }
    return true;
  }

  /** Inspects specific projects (e.g. after add or edit). */
  async function refreshProjects(ids: readonly string[]): Promise<void> {
    if (ids.length > 0) {
      await inspect(ids);
    }
  }

  /** Inspects all projects; overlapping calls coalesce into one trailing refresh. */
  function refreshAll(): Promise<void> {
    if (fullRefresh) {
      fullRefreshQueued = true;
      return fullRefresh;
    }
    refreshing.value = true;
    fullRefresh = (async () => {
      do {
        fullRefreshQueued = false;
        prune();
        const ok = await inspect(orderedIds());
        if (ok) {
          lastRefreshAt.value = Date.now();
        }
      } while (fullRefreshQueued);
    })().finally(() => {
      fullRefresh = null;
      refreshing.value = false;
    });
    return fullRefresh;
  }

  /** Refreshes everything when the last full refresh is older than STALE_AFTER_MS. */
  function refreshIfStale(now: number = Date.now()): Promise<void> {
    if (now - lastRefreshAt.value < STALE_AFTER_MS) {
      return Promise.resolve();
    }
    return refreshAll();
  }

  function forget(id: string): void {
    if (entries.value.delete(id)) {
      triggerRef(entries);
    }
  }

  /** Number of stored results (including ones not yet pruned). */
  const size = computed(() => entries.value.size);

  return {
    refreshing,
    lastRefreshAt,
    gitUnavailable,
    size,
    get,
    isMissing,
    prune,
    refreshProjects,
    refreshAll,
    refreshIfStale,
    forget,
  };
});
