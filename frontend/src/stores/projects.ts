import { computed, ref } from 'vue';
import { defineStore } from 'pinia';
import { backend } from '@/services/backend';
import type { Project, ProjectInput, Target } from '@/services/backend';
import { errorMessage } from '@/lib/errors';
import { visibleProjects as filterProjects } from '@/lib/projects';
import type { ProjectTab } from '@/lib/projects';
import { useAppStore } from './app';
import { useNotificationsStore } from './notifications';

/**
 * Project catalog state: the registered projects, search/tab/selection UI
 * state, and catalog mutations. Mutations go through the Go backend, which
 * persists them atomically; the store then applies the returned records.
 */
export const useProjectsStore = defineStore('projects', () => {
  const app = useAppStore();
  const notifications = useNotificationsStore();

  const projects = ref<Project[]>([]);
  const loaded = ref(false);
  const loading = ref(false);
  const loadError = ref<string | null>(null);
  const searchQuery = ref('');
  const tab = ref<ProjectTab>('all');
  const selectedId = ref<string | null>(null);
  let mutationCount = 0;

  const visible = computed(() =>
    filterProjects(projects.value, {
      tab: tab.value,
      query: searchQuery.value,
      sort: app.settings.projectSort,
    }),
  );

  const counts = computed(() => ({
    all: projects.value.length,
    favorites: projects.value.filter((p) => p.favorite).length,
    recent: projects.value.filter((p) => Boolean(p.lastOpened)).length,
  }));

  /** Index by ID, rebuilt when the list changes; lookups are O(1). */
  const index = computed(() => new Map(projects.value.map((p, i) => [p.id, i])));

  const selected = computed(() =>
    selectedId.value === null ? null : (byId(selectedId.value) ?? null),
  );

  function byId(id: string): Project | undefined {
    const i = index.value.get(id);
    return i === undefined ? undefined : projects.value[i];
  }

  /** Inserts a new project or replaces the one with the same ID. */
  function upsert(project: Project): void {
    if (!replaceExisting(project)) {
      projects.value.push(project);
    }
  }

  /**
   * Replaces the project with the same ID; a response for a project that was
   * removed in the meantime is ignored instead of adding it back.
   */
  function replaceExisting(project: Project): boolean {
    const i = index.value.get(project.id);
    if (i === undefined) return false;
    projects.value.splice(i, 1, project);
    return true;
  }

  /**
   * Runs mutations of one project in the order they were requested, so a
   * slow response (for example a favorite toggle) can never be applied after
   * a later removal of the same project.
   */
  const pendingById = new Map<string, Promise<unknown>>();
  function serialized<T>(id: string, run: () => Promise<T>): Promise<T> {
    const previous = pendingById.get(id) ?? Promise.resolve();
    const next = previous.then(run, run);
    const settled = next.catch(() => undefined);
    pendingById.set(id, settled);
    void settled.then(() => {
      if (pendingById.get(id) === settled) pendingById.delete(id);
    });
    return next;
  }

  let loadGeneration = 0;
  let latestLoad: Promise<boolean> = Promise.resolve(true);

  /**
   * Reloads the catalog. Only the most recent call may apply its response:
   * an older request that resolves late (e.g. a Refresh overtaken by a drop or
   * import reload) defers to the newest one, and a response that raced with a
   * local mutation is fetched again.
   */
  function load(): Promise<boolean> {
    const generation = ++loadGeneration;
    latestLoad = runLoad(generation);
    return latestLoad;
  }

  async function runLoad(generation: number): Promise<boolean> {
    loading.value = true;
    try {
      let version: number;
      let catalog: Project[];
      do {
        version = mutationCount;
        catalog = await backend.listProjects();
        if (generation !== loadGeneration) {
          return latestLoad;
        }
      } while (version !== mutationCount);
      projects.value = catalog;
      loaded.value = true;
      loadError.value = null;
      if (selectedId.value && !byId(selectedId.value)) {
        selectedId.value = null;
      }
      return true;
    } catch (err) {
      if (generation !== loadGeneration) {
        return latestLoad;
      }
      loadError.value = errorMessage(err);
      return false;
    } finally {
      if (generation === loadGeneration) {
        loading.value = false;
      }
    }
  }

  /** Adds a project; validation errors are rethrown for display in the dialog. */
  async function add(input: ProjectInput): Promise<Project> {
    const created = await backend.addProject(input);
    upsert(created);
    mutationCount += 1;
    selectedId.value = created.id;
    return created;
  }

  /** Updates a project; validation errors are rethrown for display in the dialog. */
  function update(id: string, input: ProjectInput): Promise<Project> {
    return serialized(id, async () => {
      const updated = await backend.updateProject(id, input);
      replaceExisting(updated);
      mutationCount += 1;
      return updated;
    });
  }

  function remove(id: string): Promise<boolean> {
    return serialized(id, () => removeNow(id));
  }

  async function removeNow(id: string): Promise<boolean> {
    const project = byId(id);
    try {
      await backend.removeProject(id);
      projects.value = projects.value.filter((p) => p.id !== id);
      mutationCount += 1;
      if (selectedId.value === id) {
        selectedId.value = null;
      }
      notifications.success(
        'Project removed',
        `${project?.name ?? 'Project'} was removed from ProjectHub. Files on disk were not touched.`,
      );
      return true;
    } catch (err) {
      notifications.error('Could not remove project', errorMessage(err));
      return false;
    }
  }

  function setFavorite(id: string, favorite: boolean): Promise<boolean> {
    return serialized(id, async () => {
      try {
        replaceExisting(await backend.setFavorite(id, favorite));
        mutationCount += 1;
        return true;
      } catch (err) {
        notifications.error('Could not update favorite', errorMessage(err));
        return false;
      }
    });
  }

  function toggleFavorite(id: string): Promise<boolean> {
    const project = byId(id);
    return setFavorite(id, !(project?.favorite ?? false));
  }

  /** Opens a project with a target application, or with its effective editor when target is omitted. */
  async function open(id: string, target?: Target): Promise<boolean> {
    const project = byId(id);
    try {
      const result = target
        ? await backend.openProject(id, target)
        : await backend.openProjectDefault(id);
      const current = byId(result.project.id);
      if (current && current.path === result.project.path) {
        replaceExisting(result.project);
        mutationCount += 1;
      }
      if (result.warning) {
        notifications.warning('Opened with a warning', result.warning);
        void load();
      }
      return true;
    } catch (err) {
      notifications.error(`Could not open ${project?.name ?? 'project'}`, errorMessage(err));
      return false;
    }
  }

  function select(id: string | null): void {
    selectedId.value = id;
  }

  return {
    projects,
    loaded,
    loading,
    loadError,
    searchQuery,
    tab,
    selectedId,
    visible,
    counts,
    selected,
    byId,
    upsert,
    load,
    add,
    update,
    remove,
    setFavorite,
    toggleFavorite,
    open,
    select,
  };
});
