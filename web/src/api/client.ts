/**
 * Typed fetch wrapper for the FastFarm management API (docs/UI_LAYOUT.md §5).
 *
 * Mirrors internal/core/dto.go exactly. Mock fixture mode is opt-in: set
 * VITE_USE_MOCKS=true to serve every call from src/api/mocks.ts; otherwise
 * all calls go to the real backend at /api/v1/*. Builds without the flag
 * alias ./mocks to a throwing stub (vite.config.ts), so fixture data never
 * enters the shipped bundle.
 */

import { mockApi } from './mocks';
import type {
  ClusterAddonDTO,
  ClusterAddonID,
  ClusterDTO,
  ClusterListResponse,
  ClusterNodeDTO,
  ClusterNodeRequest,
  ClusterNodesResponse,
  CreateClusterRequest,
  CreateGitRepoRequest,
  CreateImageRequest,
  ErrorResponse,
  GitRepo,
  GitRepoListResponse,
  InventoryImportResultDTO,
  ImageDTO,
  ImageLogsDTO,
  LogsResponse,
  NodeListResponse,
  NodeDTO,
  PatchNodeRequest,
  PluginActionRequest,
  PluginActionResponse,
  PluginListResponse,
  PXEHealth,
  SelectionPreviewDTO,
  SettingsDTO,
  TimeDTO,
  TimeSettingsDTO,
  UnlockerPrepareRequest,
  UnlockerStatusDTO,
  UpdateClusterAddonRequest,
  UpdateClusterRequest,
  UpdateImageRequest,
  UpdateSettingsRequest,
  UpdateTimeSettingsRequest,
  UpdateUnlockerConfigRequest,
} from './types';

const API_BASE = '/api/v1';

/** Mock mode is strictly opt-in (VITE_USE_MOCKS=true); unset means real backend. */
const raw = import.meta.env.VITE_USE_MOCKS;
export const USE_MOCKS = raw === 'true';

/** Error carrying the HTTP status + ErrorResponse.message envelope. */
export class ApiError extends Error {
  status: number;
  /** Structured error payload when the API returned one (notably YAML previews). */
  payload?: unknown;
  constructor(status: number, message: string, payload?: unknown) {
    super(message);
    this.status = status;
    this.payload = payload;
  }
}

/**
 * raw=true returns the body as a Blob instead of JSON — the kubeconfig
 * download is served as text/yaml with a Content-Disposition header, not a
 * JSON envelope (errors still come back as the standard ErrorResponse).
 */
async function request<T>(path: string, init?: RequestInit, raw = false): Promise<T> {
  const res = await fetch(`${API_BASE}${path}`, {
    ...init,
    headers: { 'Content-Type': 'application/json', ...(init?.headers ?? {}) },
  });
  if (!res.ok) {
    let msg = `${res.status} ${res.statusText}`;
    let payload: unknown;
    try {
      const body = (await res.json()) as ErrorResponse & {
        detail?: string;
        errors?: Array<{ message: string }>;
      };
      payload = body;
      if (body.error) msg = body.error;
      else if (body.detail) msg = body.detail;
      else if (body.errors?.length) msg = body.errors.map((issue) => issue.message).join('; ');
    } catch {
      /* non-JSON error body */
    }
    throw new ApiError(res.status, msg, payload);
  }
  if (res.status === 204) return undefined as T;
  if (raw) return (await res.blob()) as T;
  return (await res.json()) as T;
}

const jsonPost = (body?: unknown): RequestInit => ({
  method: 'POST',
  body: body === undefined ? undefined : JSON.stringify(body),
});
const jsonPatch = (body: unknown): RequestInit => ({
  method: 'PATCH',
  body: JSON.stringify(body),
});
const jsonPut = (body: unknown): RequestInit => ({
  method: 'PUT',
  body: JSON.stringify(body),
});
const yamlPost = (body: string): RequestInit => ({
  method: 'POST',
  body,
  headers: { 'Content-Type': 'application/yaml' },
});

// --- Nodes ---------------------------------------------------------------

export async function listNodes(): Promise<NodeListResponse> {
  return USE_MOCKS ? mockApi.listNodes() : request<NodeListResponse>('/nodes');
}

export async function getNode(id: string): Promise<NodeDTO> {
  return USE_MOCKS ? mockApi.getNode(id) : request<NodeDTO>(`/nodes/${encodeURIComponent(id)}`);
}

export async function patchNode(id: string, req: PatchNodeRequest): Promise<NodeDTO> {
  return USE_MOCKS
    ? mockApi.patchNode(id, req)
    : request<NodeDTO>(`/nodes/${encodeURIComponent(id)}`, jsonPatch(req));
}

export async function deleteNode(id: string): Promise<void> {
  if (USE_MOCKS) return mockApi.deleteNode(id);
  await request<void>(`/nodes/${encodeURIComponent(id)}`, { method: 'DELETE' });
}

/** Queue a one-shot soft in-band OS reboot for an Online node. */
export async function rebootNode(id: string): Promise<NodeDTO> {
  return USE_MOCKS
    ? mockApi.rebootNode(id)
    : request<NodeDTO>(`/nodes/${encodeURIComponent(id)}/reboot`, jsonPost());
}

/** Cancel a queued in-band reboot before the next ready heartbeat consumes it. */
export async function cancelNodeReboot(id: string): Promise<NodeDTO> {
  return USE_MOCKS
    ? mockApi.cancelNodeReboot(id)
    : request<NodeDTO>(`/nodes/${encodeURIComponent(id)}/reboot`, { method: 'DELETE' });
}

// --- Portable node inventory -------------------------------------------------

/** GET /api/v1/inventory/export — deterministic nodes-only YAML download. */
export async function exportInventory(includeBMCPasswords = false): Promise<Blob> {
  if (USE_MOCKS) return mockApi.exportInventory(includeBMCPasswords);
  return request<Blob>('/inventory/export' + (includeBMCPasswords ? '?include_bmc_passwords=true' : ''), undefined, true);
}

/** POST /api/v1/inventory/import — strict YAML preview or atomic apply. */
export async function importInventory(yamlText: string, dryRun: boolean): Promise<InventoryImportResultDTO> {
  if (USE_MOCKS) return mockApi.importInventory(yamlText, dryRun);
  return request<InventoryImportResultDTO>(`/inventory/import?dry_run=${dryRun}`, yamlPost(yamlText));
}

// --- Companion plugins -------------------------------------------------------

/** GET /api/v1/plugins — registered manifests with computed liveness. */
export async function listPlugins(): Promise<PluginListResponse> {
  return USE_MOCKS ? mockApi.listPlugins() : request<PluginListResponse>('/plugins');
}

/** DELETE /api/v1/plugins/{name} — remove a plugin manifest (204). */
export async function deletePlugin(name: string): Promise<void> {
  if (USE_MOCKS) return mockApi.deletePlugin(name);
  await request<void>(`/plugins/${encodeURIComponent(name)}`, { method: 'DELETE' });
}

/** POST /api/v1/plugins/{name}/actions/{capability} — proxy an operator action. */
export async function runPluginAction(
  name: string,
  capability: string,
  body: PluginActionRequest,
): Promise<PluginActionResponse> {
  return USE_MOCKS
    ? mockApi.runPluginAction(name, capability, body)
    : request<PluginActionResponse>(`/plugins/${encodeURIComponent(name)}/actions/${encodeURIComponent(capability)}`, jsonPost(body));
}

// --- Images -----------------------------------------------------------------

export async function listImages(): Promise<{ images: ImageDTO[] }> {
  return USE_MOCKS ? mockApi.listImages() : request<{ images: ImageDTO[] }>('/images');
}

export async function createImage(req: CreateImageRequest): Promise<ImageDTO> {
  return USE_MOCKS ? mockApi.createImage(req) : request<ImageDTO>('/images', jsonPost(req));
}

export async function updateImage(id: string, req: UpdateImageRequest): Promise<ImageDTO> {
  return USE_MOCKS
    ? mockApi.updateImage(id, req)
    : request<ImageDTO>(`/images/${encodeURIComponent(id)}`, jsonPatch(req));
}

export async function deleteImage(id: string): Promise<void> {
  if (USE_MOCKS) return mockApi.deleteImage(id);
  await request<void>(`/images/${encodeURIComponent(id)}`, { method: 'DELETE' });
}

export async function buildImage(id: string): Promise<ImageDTO> {
  return USE_MOCKS
    ? mockApi.buildImage(id)
    : request<ImageDTO>(`/images/${encodeURIComponent(id)}/build`, jsonPost());
}

export async function imageLogs(id: string): Promise<ImageLogsDTO> {
  return USE_MOCKS ? mockApi.imageLogs(id) : request<ImageLogsDTO>(`/images/${encodeURIComponent(id)}/logs`);
}

// --- Selection preview -------------------------------------------------------

export async function selectionPreview(): Promise<SelectionPreviewDTO> {
  return USE_MOCKS ? mockApi.selectionPreview() : request<SelectionPreviewDTO>('/selection/preview');
}

// --- Git repos ---------------------------------------------------------------

export async function listGitRepos(): Promise<GitRepoListResponse> {
  return USE_MOCKS ? mockApi.listGitRepos() : request<GitRepoListResponse>('/git/repos');
}

export async function createGitRepo(req: CreateGitRepoRequest): Promise<GitRepo> {
  return USE_MOCKS ? mockApi.createGitRepo(req) : request<GitRepo>('/git/repos', jsonPost(req));
}

/** DELETE /api/v1/git/repos/{id} — disconnect a repo (204; 404 if unknown). */
export async function deleteGitRepo(id: string): Promise<void> {
  if (USE_MOCKS) return mockApi.deleteGitRepo(id);
  await request<void>(`/git/repos/${encodeURIComponent(id)}`, { method: 'DELETE' });
}

/** POST /api/v1/git/sync — response shape assumed to be GitRepoListResponse. */
export async function syncGitRepos(): Promise<GitRepoListResponse> {
  return USE_MOCKS ? mockApi.syncGitRepos() : request<GitRepoListResponse>('/git/sync', jsonPost());
}

// --- Clusters (docs/PLANS/kubernetes-clustering.md Slice A) ---------------------

/** GET /api/v1/clusters — every cluster with its computed status (D6). */
export async function listClusters(): Promise<ClusterListResponse> {
  return USE_MOCKS ? mockApi.listClusters() : request<ClusterListResponse>('/clusters');
}

/** POST /api/v1/clusters (201) — the join token is generated server-side (D3). */
export async function createCluster(req: CreateClusterRequest): Promise<ClusterDTO> {
  return USE_MOCKS ? mockApi.createCluster(req) : request<ClusterDTO>('/clusters', jsonPost(req));
}

/** PATCH /api/v1/clusters/{id} — rename, re-point the image, or rotate the join token. */
export async function updateCluster(id: string, req: UpdateClusterRequest): Promise<ClusterDTO> {
  return USE_MOCKS
    ? mockApi.updateCluster(id, req)
    : request<ClusterDTO>(`/clusters/${encodeURIComponent(id)}`, jsonPatch(req));
}

/** DELETE /api/v1/clusters/{id} (204) — members return to unassigned. */
export async function deleteCluster(id: string): Promise<void> {
  if (USE_MOCKS) return mockApi.deleteCluster(id);
  await request<void>(`/clusters/${encodeURIComponent(id)}`, { method: 'DELETE' });
}

/** GET /api/v1/clusters/{id}/nodes — membership rows (MAC + role + node summary). */
export async function listClusterNodes(id: string): Promise<ClusterNodesResponse> {
  return USE_MOCKS
    ? mockApi.listClusterNodes(id)
    : request<ClusterNodesResponse>(`/clusters/${encodeURIComponent(id)}/nodes`);
}

/** POST /api/v1/clusters/{id}/nodes — assign a node by MAC (D4); 409 on a second control-plane. */
export async function assignClusterNode(id: string, req: ClusterNodeRequest): Promise<ClusterNodeDTO> {
  return USE_MOCKS
    ? mockApi.assignClusterNode(id, req)
    : request<ClusterNodeDTO>(`/clusters/${encodeURIComponent(id)}/nodes`, jsonPost(req));
}

/** DELETE /api/v1/clusters/{id}/nodes/{mac} — unassign (204). */
export async function unassignClusterNode(id: string, mac: string): Promise<void> {
  if (USE_MOCKS) return mockApi.unassignClusterNode(id, mac);
  await request<void>(`/clusters/${encodeURIComponent(id)}/nodes/${encodeURIComponent(mac)}`, { method: 'DELETE' });
}

/**
 * GET /api/v1/clusters/{id}/kubeconfig — raw YAML download (Content-Disposition
 * attachment); 409 until the control-plane node has uploaded it once k3s is up.
 */
export async function downloadKubeconfig(id: string): Promise<Blob> {
  if (USE_MOCKS) return mockApi.downloadKubeconfig(id);
  return request<Blob>(`/clusters/${encodeURIComponent(id)}/kubeconfig`, undefined, true);
}

// --- Cluster add-ons (GPU operators, docs/PLANS/kubernetes-gpu-operators.md) ----

/**
 * GET /api/v1/clusters/{id}/addons — every catalog entry in canonical order
 * with defaults synthesized for add-ons without a config row yet. The reply
 * is a bare ClusterAddonDTO[] (no list envelope — frozen Slice B contract).
 */
export async function listClusterAddons(id: string): Promise<ClusterAddonDTO[]> {
  return USE_MOCKS
    ? mockApi.listClusterAddons(id)
    : request<ClusterAddonDTO[]>(`/clusters/${encodeURIComponent(id)}/addons`);
}

/**
 * PUT /api/v1/clusters/{id}/addons/{addonId} — optional patch (enabled,
 * driver_mode, chart_version, values_yaml); nil fields stay unchanged and a
 * real config change re-arms the agent-reported status (D1/D6).
 */
export async function updateClusterAddon(
  id: string,
  addonId: ClusterAddonID,
  req: UpdateClusterAddonRequest,
): Promise<ClusterAddonDTO> {
  return USE_MOCKS
    ? mockApi.updateClusterAddon(id, addonId, req)
    : request<ClusterAddonDTO>(`/clusters/${encodeURIComponent(id)}/addons/${encodeURIComponent(addonId)}`, jsonPut(req));
}

// --- PXE health + settings ------------------------------------------------------

export async function pxeHealth(): Promise<PXEHealth> {
  return USE_MOCKS ? mockApi.pxeHealth() : request<PXEHealth>('/pxe/health');
}

export async function getSettings(): Promise<SettingsDTO> {
  return USE_MOCKS ? mockApi.getSettings() : request<SettingsDTO>('/settings');
}

export async function updateSettings(req: UpdateSettingsRequest): Promise<SettingsDTO> {
  return USE_MOCKS
    ? mockApi.updateSettings(req)
    : request<SettingsDTO>('/settings', jsonPatch(req));
}

// --- Time management (docs/DESIGN_SPEC.md §9.8) --------------------------------

/** GET /api/v1/time — cluster time source of truth, upstream NTP status, settings, per-node clock table. */
export async function getTime(): Promise<TimeDTO> {
  return USE_MOCKS ? mockApi.getTime() : request<TimeDTO>('/time');
}

/** PATCH /api/v1/time — stateless NTP settings + global opt-in RTC sync switch. */
export async function updateTime(req: UpdateTimeSettingsRequest): Promise<TimeSettingsDTO> {
  return USE_MOCKS
    ? mockApi.updateTime(req)
    : request<TimeSettingsDTO>('/time', jsonPatch(req));
}

// --- Server logs ----------------------------------------------------------------

/**
 * GET /api/v1/logs?after=<seq>&limit=<n> — the server log tail (Logs page).
 * after=0 (no cursor yet) returns the newest limit lines; after=N returns
 * lines with Seq > N oldest-first (pass the previous response's next_seq
 * back to tail without gaps). limit defaults server-side to 500, capped 5000.
 */
export async function listLogs(after: number, limit: number): Promise<LogsResponse> {
  return USE_MOCKS ? mockApi.listLogs(after, limit) : request<LogsResponse>(`/logs?after=${after}&limit=${limit}`);
}

// --- NVIDIA UEFI Unlocker -------------------------------------------------------

/** GET /api/v1/unlocker — toolchain availability, staged families, and global config. */
export async function getUnlockerStatus(): Promise<UnlockerStatusDTO> {
  return USE_MOCKS ? mockApi.getUnlockerStatus() : request<UnlockerStatusDTO>('/unlocker');
}

/** PATCH /api/v1/unlocker — update global nv-uefi-unlocker settings. */
export async function updateUnlockerConfig(req: UpdateUnlockerConfigRequest): Promise<UnlockerStatusDTO> {
  return USE_MOCKS
    ? mockApi.updateUnlockerConfig(req)
    : request<UnlockerStatusDTO>('/unlocker', jsonPatch(req));
}

/** POST /api/v1/unlocker/prepare — stage NVIDIA firmware assets for selected families. */
export async function prepareUnlockerAssets(req?: UnlockerPrepareRequest): Promise<UnlockerStatusDTO> {
  return USE_MOCKS
    ? mockApi.prepareUnlockerAssets(req)
    : request<UnlockerStatusDTO>('/unlocker/prepare', jsonPost(req ?? {}));
}
