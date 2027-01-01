/**
 * Mock fixture mode (Wave 1): in-memory stand-in for internal/api (Wave 2C).
 *
 * Strictly opt-in (VITE_USE_MOCKS=true): with the flag off, vite.config.ts
 * aliases this module to src/api/mocks.stub.ts, so these fixtures never
 * enter the built bundle. Fixtures exercise every
 * UI state from docs/UI_LAYOUT.md:
 *   - all 5 MVP node statuses (discovering/booting/online/offline/disabled),
 *   - all 4 build statuses (pending/building/ready/failed),
 *   - a PXE UDP/69 port-conflict case (URL: ?ff_mock=conflict),
 *   - Head-Node Mode built-in DHCP/DNS/NAT gateway case (URL: ?ff_mock=dhcp,
 *     docs/DHCP_GATEWAY.md §6),
 *   - 2 seeded clusters (ready + provisioning) exercising the Clustering
 *     page end-to-end (docs/PLANS/kubernetes-clustering.md Slice A),
 *   - selection-preview rows with Changed true AND false (plus every Reason
 *     string from the contract: Pinned / Score / Fallback default / No eligible image),
 *   - a timer-driven live feed simulating GET /api/v1/events,
 *   - a seeded server log ring + live ambient tail simulating
 *     GET /api/v1/logs (docs/PLANS/logs-page.md).
 *
 * Mutations (PATCH/POST/DELETE) mutate module state for the session so every
 * control in the UI is exercisable end-to-end without a backend.
 */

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
  EventDTO,
  GitRepo,
  GitRepoListResponse,
  HardwareReport,
  InventoryImportResultDTO,
  ImageDTO,
  ImageLogsDTO,
  LogLine,
  LogsResponse,
  NodeListResponse,
  NodeDTO,
  PatchNodeRequest,
  PluginActionRequest,
  PluginActionResponse,
  PluginDTO,
  PluginListResponse,
  PXEHealth,
  PreviewRowDTO,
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
  UpstreamNTPDTO,
  NodeClockDTO,
} from './types';

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

const T0 = Date.now();
const ago = (ms: number) => new Date(T0 - ms).toISOString();
const MIN = 60_000;
const HOUR = 60 * MIN;
const DAY = 24 * HOUR;

/** Simulated network latency for mock API calls. */
const delay = (ms = 90 + Math.random() * 90) => new Promise((r) => setTimeout(r, ms));
const clone = <T>(v: T): T => structuredClone(v);

/** Small PRNG (mulberry32) for jittered mock feed/log events. */
function mulberry32(seed: number) {
  let a = seed >>> 0;
  return () => {
    a |= 0;
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

// ---------------------------------------------------------------------------
// Fixtures — hardware reports
// ---------------------------------------------------------------------------

const hwNode01: HardwareReport = {
  mac: 'aa:bb:cc:dd:ee:01',
  hostname: 'node-01',
  system_uuid: '3f9a2b1c-77d4-4a1e-9c2b-0d1e88f4a901',
  manufacturer: 'Supermicro',
  product_name: 'SYS-421GE-TNHR',
  arch: 'x86_64',
  cpu_model: 'AMD EPYC 9354',
  cpu_cores: 32,
  cpu_threads: 64,
  memory_mib: 262144,
  nics: [
    { name: 'enp1s0f0', mac: 'aa:bb:cc:dd:ee:01', speed_mbps: 10000, link_up: true },
    { name: 'enp1s0f1', mac: 'aa:bb:cc:dd:ee:12', speed_mbps: 1000, link_up: false },
  ],
  pci_devices: [
    { vendor_id: '0x10de', device_id: '0x2330', class: '0x0302', summary: 'NVIDIA H100 80GB HBM3' },
    { vendor_id: '0x10de', device_id: '0x2330', class: '0x0302', summary: 'NVIDIA H100 80GB HBM3' },
    { vendor_id: '0x15b3', device_id: '0x1017', class: '0x0207', summary: 'Mellanox ConnectX-6 InfiniBand HDR' },
  ],
  block_devices: [
    { name: 'nvme0n1', size_bytes: 3840755980288, transport: 'nvme', model: 'Solidigm D5-P5336' },
    { name: 'nvme1n1', size_bytes: 3840755980288, transport: 'nvme', model: 'Solidigm D5-P5336' },
    { name: 'sda', size_bytes: 960197124096, transport: 'sata', model: 'Samsung 870 EVO' },
  ],
};

const hwNode02: HardwareReport = {
  mac: 'aa:bb:cc:dd:ee:02',
  hostname: 'node-02',
  system_uuid: 'b21c88aa-11f0-4c9d-8a77-55aa1c02ee02',
  manufacturer: 'Gigabyte',
  product_name: 'MZ73-HB0',
  arch: 'x86_64',
  cpu_model: 'AMD EPYC 7313P',
  cpu_cores: 16,
  cpu_threads: 32,
  memory_mib: 131072,
  nics: [{ name: 'enp65s0', mac: 'aa:bb:cc:dd:ee:02', speed_mbps: 1000, link_up: true }],
  pci_devices: [
    { vendor_id: '0x10de', device_id: '0x20f1', class: '0x0302', summary: 'NVIDIA A100-SXM4-40GB' },
  ],
  block_devices: [
    { name: 'nvme0n1', size_bytes: 1920383410176, transport: 'nvme', model: 'WD PC SN810' },
  ],
};

const hwNode04: HardwareReport = {
  mac: 'aa:bb:cc:dd:ee:04',
  hostname: 'node-04',
  system_uuid: '90ee1234-5678-4abc-def0-123456789abc',
  manufacturer: 'Dell Inc.',
  product_name: 'PowerEdge R650',
  arch: 'x86_64',
  cpu_model: 'Intel Xeon Silver 4310',
  cpu_cores: 12,
  cpu_threads: 24,
  memory_mib: 65536,
  nics: [
    { name: 'enp2s0', mac: 'aa:bb:cc:dd:ee:04', speed_mbps: 1000, link_up: true },
    { name: 'enp3s0', mac: 'aa:bb:cc:dd:ee:44', speed_mbps: 0, link_up: false },
  ],
  pci_devices: [],
  block_devices: [
    { name: 'sda', size_bytes: 480103981056, transport: 'sata', model: 'INTEL SSDSC2KB48' },
    { name: 'sdb', size_bytes: 480103981056, transport: 'sata', model: 'INTEL SSDSC2KB48' },
  ],
};

const hwNode05: HardwareReport = {
  mac: 'aa:bb:cc:dd:ee:05',
  hostname: 'workstation-05',
  system_uuid: 'deadbeef-05aa-bb00-cc11-dd22ee33ff44',
  manufacturer: 'LENOVO',
  product_name: 'ThinkStation P360',
  arch: 'x86_64',
  cpu_model: 'Intel Core i5-12500',
  cpu_cores: 6,
  cpu_threads: 12,
  memory_mib: 32768,
  nics: [{ name: 'enp0s31f6', mac: 'aa:bb:cc:dd:ee:05', speed_mbps: 1000, link_up: true }],
  pci_devices: [],
  block_devices: [
    { name: 'nvme0n1', size_bytes: 500107862016, transport: 'nvme', model: 'Samsung 970 EVO Plus' },
  ],
};

const hwNode06: HardwareReport = {
  mac: 'aa:bb:cc:dd:ee:06',
  hostname: 'compute-06',
  system_uuid: '6c0ffee0-1234-4def-89ab-ccddee0006ff',
  manufacturer: 'ASRock Rack',
  product_name: 'ROMED8-2T',
  arch: 'x86_64',
  cpu_model: 'AMD EPYC 9124',
  cpu_cores: 16,
  cpu_threads: 32,
  memory_mib: 131072,
  nics: [
    { name: 'enp4s0', mac: 'aa:bb:cc:dd:ee:06', speed_mbps: 25000, link_up: true },
    { name: 'enp5s0', mac: 'aa:bb:cc:dd:ee:65', speed_mbps: 25000, link_up: true },
  ],
  pci_devices: [
    { vendor_id: '0x1002', device_id: '0x740c', class: '0x0302', summary: 'AMD Instinct MI210' },
    { vendor_id: '0x15b3', device_id: '0x101b', class: '0x0207', summary: 'Mellanox ConnectX-6 Dx 25GbE' },
  ],
  block_devices: [
    { name: 'nvme0n1', size_bytes: 1920383410176, transport: 'nvme', model: 'Micron 7450 MAX' },
  ],
};

const hwNode07: HardwareReport = {
  mac: 'aa:bb:cc:dd:ee:07',
  hostname: 'edge-07',
  system_uuid: 'ra9b1ry-0007-4aaa-b0b0-707070707007',
  manufacturer: 'Raspberry Pi',
  product_name: 'Raspberry Pi 5 Model B',
  arch: 'arm64',
  cpu_model: 'Broadcom BCM2712',
  cpu_cores: 4,
  cpu_threads: 4,
  memory_mib: 8192,
  nics: [
    { name: 'eth0', mac: 'aa:bb:cc:dd:ee:07', speed_mbps: 1000, link_up: true },
    { name: 'wlan0', mac: 'aa:bb:cc:dd:ee:77', speed_mbps: 0, link_up: false },
  ],
  pci_devices: [],
  block_devices: [
    { name: 'mmcblk0', size_bytes: 63106314240, transport: 'unknown', model: 'SD64G' },
  ],
};

// ---------------------------------------------------------------------------
// Fixtures — nodes (all 5 MVP statuses; 8 nodes total)
// ---------------------------------------------------------------------------

function mkNode(n: Partial<NodeDTO> & Pick<NodeDTO, 'id' | 'mac' | 'status' | 'arch'>): NodeDTO {
  return {
    tags: [],
    auto_tags: [],
    manual_tags: [],
    has_bmc_password: false,
    created_at: ago(6 * DAY),
    ...n,
  };
}

const seedNodes: NodeDTO[] = [
  mkNode({
    id: 'node-01',
    mac: 'aa:bb:cc:dd:ee:01',
    hostname: 'node-01',
    status: 'online',
    arch: 'x86_64',
    ip_address: '192.168.1.41',
    system_uuid: hwNode01.system_uuid,
    manufacturer: 'Supermicro',
    product_name: 'SYS-421GE-TNHR',
    tags: ['#x86_64', '#nvidia', '#nvme', '#k8s'],
    auto_tags: ['#x86_64', '#nvidia', '#nvme'],
    manual_tags: ['#k8s'],
    pinned_image_id: 'img-k8s',
    pinned_image_name: 'k8s',
    last_booted_image_id: 'img-k8s',
    last_booted_image_name: 'k8s',
    cluster_id: 'cluster-alpha',
    cluster_role: 'control-plane',
    k8s_node: 'node-01',
    k8s_ready: true,
    // Synced within the ±2000ms threshold; UTC RTC.
    clock_offset_ms: 12,
    clock_tz: 'UTC',
    rtc_utc: true,
    last_seen_at: ago(5_000),
    hardware: hwNode01,
  }),
  mkNode({
    id: 'node-02',
    mac: 'aa:bb:cc:dd:ee:02',
    hostname: 'node-02',
    status: 'booting',
    arch: 'x86_64',
    system_uuid: hwNode02.system_uuid,
    manufacturer: 'Gigabyte',
    product_name: 'MZ73-HB0',
    tags: ['#x86_64', '#nvidia', '#k8s'],
    auto_tags: ['#x86_64', '#nvidia'],
    manual_tags: ['#k8s'],
    pinned_image_id: 'img-k8s',
    pinned_image_name: 'k8s',
    last_booted_image_id: 'img-default',
    last_booted_image_name: 'default',
    cluster_id: 'cluster-beta',
    cluster_role: 'control-plane',
    // Significantly skewed (|−2400| > 2000ms): trips the Time page's skew
    // warning and the K8s clock-skew preflight on cluster-beta.
    clock_offset_ms: -2400,
    clock_tz: 'UTC',
    rtc_utc: true,
    last_seen_at: ago(12_000),
    hardware: hwNode02,
  }),
  mkNode({
    id: 'node-03',
    mac: 'aa:bb:cc:dd:ee:03',
    status: 'discovering',
    // arch unknown until the Discovery OS scan completes; fixture assumes x86_64.
    arch: 'x86_64',
    last_seen_at: ago(3_000),
    // hardware omitted: discovery scan still running.
  }),
  mkNode({
    id: 'node-04',
    mac: 'aa:bb:cc:dd:ee:04',
    hostname: 'node-04',
    status: 'offline',
    arch: 'x86_64',
    ip_address: '192.168.1.44',
    system_uuid: hwNode04.system_uuid,
    manufacturer: 'Dell Inc.',
    product_name: 'PowerEdge R650',
    tags: ['#x86_64', '#k8s'],
    auto_tags: ['#x86_64'],
    manual_tags: ['#k8s'],
    pinned_image_id: 'img-k8s',
    pinned_image_name: 'k8s',
    last_booted_image_id: 'img-default',
    last_booted_image_name: 'default',
    cluster_id: 'cluster-beta',
    cluster_role: 'worker',
    // Timezone differs from the cluster default AND the RTC is kept in
    // local time while the OS runs UTC: two discrepancy issues on the
    // Time page (clock may jump on reboot).
    clock_offset_ms: 80,
    clock_tz: 'Europe/Berlin',
    rtc_utc: false,
    last_seen_at: ago(14 * MIN),
    hardware: hwNode04,
  }),
  mkNode({
    id: 'node-05',
    mac: 'aa:bb:cc:dd:ee:05',
    hostname: 'workstation-05',
    status: 'disabled',
    arch: 'x86_64',
    system_uuid: hwNode05.system_uuid,
    manufacturer: 'LENOVO',
    product_name: 'ThinkStation P360',
    tags: ['#x86_64', '#rack-2'],
    auto_tags: ['#x86_64'],
    manual_tags: ['#rack-2'],
    last_booted_image_id: 'img-default',
    last_booted_image_name: 'default',
    last_seen_at: ago(2 * HOUR),
    hardware: hwNode05,
  }),
  mkNode({
    id: 'node-06',
    mac: 'aa:bb:cc:dd:ee:06',
    hostname: 'compute-06',
    status: 'online',
    arch: 'x86_64',
    ip_address: '192.168.1.46',
    system_uuid: hwNode06.system_uuid,
    manufacturer: 'ASRock Rack',
    product_name: 'ROMED8-2T',
    tags: ['#x86_64', '#amd', '#infiniband', '#k8s'],
    auto_tags: ['#x86_64', '#amd', '#infiniband'],
    manual_tags: ['#k8s'],
    pinned_image_id: 'img-k8s',
    pinned_image_name: 'k8s',
    last_booted_image_id: 'img-default',
    last_booted_image_name: 'default',
    cluster_id: 'cluster-alpha',
    cluster_role: 'worker',
    k8s_node: 'compute-06',
    k8s_ready: true,
    last_seen_at: ago(12_000),
    hardware: hwNode06,
  }),
  mkNode({
    id: 'node-07',
    mac: 'aa:bb:cc:dd:ee:07',
    hostname: 'edge-07',
    status: 'offline',
    arch: 'arm64',
    system_uuid: hwNode07.system_uuid,
    manufacturer: 'Raspberry Pi',
    product_name: 'Raspberry Pi 5 Model B',
    tags: ['#arm64'],
    auto_tags: ['#arm64'],
    manual_tags: [],
    last_seen_at: ago(3 * HOUR),
    hardware: hwNode07,
  }),
  // Unassigned #k8s node: the Clustering page's bulk "add all #k8s nodes"
  // has something to work with out of the box.
  mkNode({
    id: 'node-08',
    mac: 'aa:bb:cc:dd:ee:08',
    hostname: 'worker-08',
    status: 'online',
    arch: 'x86_64',
    ip_address: '192.168.1.48',
    manufacturer: 'Supermicro',
    product_name: 'SYS-E300-9D',
    tags: ['#x86_64', '#k8s'],
    auto_tags: ['#x86_64'],
    manual_tags: ['#k8s'],
    last_booted_image_id: 'img-default',
    last_booted_image_name: 'default',
    last_seen_at: ago(8_000),
  }),
];

// ---------------------------------------------------------------------------
// Fixtures — companion plugins (online node actions + offline global actions)
// ---------------------------------------------------------------------------

const seedPlugins: PluginDTO[] = [
  {
    name: 'redfish',
    version: '1.0.0',
    callback_url: 'http://127.0.0.1:8081',
    needs_bmc_creds: true,
    status: 'online',
    capabilities: [
      {
        id: 'power.reboot',
        label: 'Reboot (Redfish)',
        scope: 'node',
        confirm: true,
        danger: true,
      },
      {
        id: 'image.mount',
        label: 'Mount Remote Image',
        scope: 'node',
        params: [
          {
            name: 'url',
            label: 'Image URL',
            type: 'url',
            required: true,
            placeholder: 'https://example.test/ubuntu.iso',
          },
          {
            name: 'name',
            label: 'Media Name',
            type: 'string',
            default: 'ubuntu.iso',
          },
        ],
      },
    ],
    hooks: ['node.updated'],
    last_seen_at: ago(5_000),
  },
  {
    name: 'switch',
    version: '0.9.0',
    callback_url: 'http://127.0.0.1:8082',
    needs_bmc_creds: false,
    status: 'offline',
    capabilities: [
      {
        id: 'switch.status',
        label: 'Switch Status',
        scope: 'global',
      },
    ],
    hooks: [],
    last_seen_at: ago(2 * HOUR),
  },
];

// ---------------------------------------------------------------------------
// Fixtures — images (all 4 build statuses)
// ---------------------------------------------------------------------------

const seedImages: ImageDTO[] = [
  {
    id: 'img-default',
    name: 'default',
    arch: 'x86_64',
    source: 'ui',
    build_status: 'ready',
    tags: [{ tag: '#x86_64', required: false }],
    priority: 0,
    is_default: true,
    is_diagnostics: false,
    enabled: true,
    updated_at: ago(3 * DAY),
  },
  {
    id: 'img-gpu-ubuntu24',
    name: 'gpu-ubuntu24',
    arch: 'x86_64',
    source: 'git',
    git_commit: 'a1b2c3d9e8f706152433445566778899aabbccdd',
    built_commit: 'a1b2c3d9e8f706152433445566778899aabbccdd',
    oci_ref: 'ghcr.io/fastfarm/gpu-ubuntu24:24.04-cuda12',
    build_status: 'ready',
    tags: [
      { tag: '#nvidia', required: true },
      { tag: '#cuda', required: false },
    ],
    priority: 20,
    is_default: false,
    is_diagnostics: false,
    enabled: true,
    updated_at: ago(4 * HOUR),
  },
  {
    // The k3s cluster image (docs/PLANS/kubernetes-clustering.md, Track C):
    // #k8s is a required tag, priority below the compute defaults.
    id: 'img-k8s',
    name: 'k8s',
    arch: 'x86_64',
    source: 'ui',
    containerfile_path: 'images/k8s/Containerfile',
    build_status: 'ready',
    tags: [{ tag: '#k8s', required: true }],
    priority: 5,
    is_default: false,
    is_diagnostics: false,
    enabled: true,
    updated_at: ago(6 * HOUR),
  },
  {
    // GPU worker recipes (docs/PLANS/kubernetes-gpu-operators.md Track F):
    // Ubuntu 24.04 + pinned k3s + prebuilt driver modules, assigned via the
    // per-node image override while the control-plane stays on the light
    // Alpine k8s image.
    id: 'img-k8s-nvidia',
    name: 'k8s-nvidia-x86_64',
    arch: 'x86_64',
    source: 'git',
    git_commit: 'f3c9a1e2b47d58061c2e9a4d8b0f6e3c7a5d1b90',
    built_commit: '1234abcd5678ef90123456789abcdef0123456789',
    update_available: true,
    oci_ref: 'ghcr.io/fastfarm/k8s-nvidia:ubuntu24.04-550-open',
    build_status: 'ready',
    tags: [
      { tag: '#k8s', required: true },
      { tag: '#nvidia', required: true },
    ],
    priority: 10,
    is_default: false,
    is_diagnostics: false,
    enabled: true,
    updated_at: ago(3 * HOUR),
  },
  {
    id: 'img-k8s-rocm',
    name: 'k8s-rocm-x86_64',
    arch: 'x86_64',
    source: 'git',
    git_commit: '9e2d7c4a1b8f3065d2c7e9a4b1f0d6c3a8e5b2f1',
    oci_ref: 'ghcr.io/fastfarm/k8s-rocm:ubuntu24.04',
    build_status: 'ready',
    tags: [
      { tag: '#k8s', required: true },
      { tag: '#amd', required: true },
    ],
    priority: 10,
    is_default: false,
    is_diagnostics: false,
    enabled: true,
    updated_at: ago(3 * HOUR),
  },
  {
    id: 'img-cpu-compute',
    name: 'cpu-compute',
    arch: 'x86_64',
    source: 'ui',
    containerfile_path: 'images/cpu-compute/Containerfile',
    build_status: 'building',
    tags: [{ tag: '#x86_64', required: false }],
    priority: 10,
    is_default: false,
    is_diagnostics: false,
    enabled: true,
    updated_at: ago(2 * MIN),
  },
  {
    id: 'img-rocky9-min',
    name: 'rocky9-min',
    arch: 'x86_64',
    source: 'ui',
    oci_ref: 'quay.io/rockylinux/rockylinux:9',
    build_status: 'pending',
    build_queued: true,
    tags: [
      { tag: '#rocky', required: false },
      { tag: '#x86_64', required: false },
    ],
    priority: 5,
    is_default: false,
    is_diagnostics: false,
    enabled: true,
    updated_at: ago(30 * MIN),
  },
  {
    id: 'img-debug-live',
    name: 'debug-live',
    arch: 'x86_64',
    source: 'ui',
    containerfile_path: 'images/debug-live/Containerfile',
    build_status: 'failed',
    tags: [],
    priority: 0,
    is_default: false,
    is_diagnostics: false,
    enabled: true,
    updated_at: ago(26 * HOUR),
  },
];

const seedBuildLogs = new Map<string, string>([
  [
    'img-cpu-compute',
    [
      '[builder] queueing build cpu-compute (source=ui)',
      '[buildah] STEP 1/6: FROM docker.io/library/alpine:3.20',
      '[buildah] STEP 2/6: RUN apk add --no-cache linux-hardened dracut',
      '[buildah] STEP 3/6: COPY rootfs-overlay/ /',
      '[builder] packing rootfs → rootfs.squashfs (zstd, level 19)',
    ].join('\n'),
  ],
  [
    'img-debug-live',
    [
      '[builder] queueing build debug-live (source=ui)',
      '[buildah] STEP 1/4: FROM docker.io/library/ubuntu:24.04',
      '[buildah] ERROR: containerfile line 3: instruction not supported',
      '[builder] build failed: exit status 125',
    ].join('\n'),
  ],
]);

// ---------------------------------------------------------------------------
// Fixtures — git repos, settings, PXE health, clusters
// ---------------------------------------------------------------------------

const seedRepos: GitRepo[] = [
  {
    id: 'repo-1',
    url: 'https://github.com/fastfarm/images',
    branch: 'main',
    poll_interval_sec: 300,
    last_commit: 'a1b2c3d9e8f7',
    last_synced_at: ago(4 * MIN),
    created_at: ago(10 * DAY),
  },
];

const seedSettings: SettingsDTO = {
  // "" = unset → HealthBar shows the "+ Set Default SSH Key" popover CTA.
  ssh_pubkey: '',
};

// §9.8 time management fixtures: one upstream configured (relay mode off),
// UTC cluster default, RTC sync off (the non-destructive default).
const seedTimeSettings: TimeSettingsDTO = {
  ntp_servers: ['time.cloudflare.com'],
  default_tz: 'UTC',
  rtc_sync: false,
};

const seedUnlockerStatus: UnlockerStatusDTO = {
  available: true,
  version: 'v2.3.0-rc7',
  preparing: false,
  boot_efi_ready: true,
  families: [
    { family: 'tu10x', ready: false, missing_files: ['tu10x-fsp.bin', 'tu10x-payload.bin'], total_bytes: 0 },
    { family: 'tu11x', ready: false, missing_files: ['tu11x-fsp.bin'], total_bytes: 0 },
    { family: 'ga102', ready: true, total_bytes: 4_194_304 },
    { family: 'ad102', ready: false, missing_files: ['ad102-fsp.bin'], total_bytes: 0 },
  ],
  config: {
    mode: 'off',
    countdown_sec: 3,
    reconnect: 'on',
    quadro: false,
    fail_policy: 'continue',
    tu10x_payload: 'all-gates',
    extra_tx_ini: '',
  },
  eligible_nodes: 0,
};

// Seeded kubeconfig blobs: only clusters whose control-plane has uploaded one
// have an entry (the UI download button stays disabled until then, mirroring
// the server's 409). cluster-alpha's CP is up, so it has one.
const mockKubeconfigs = new Map<string, string>([
  [
    'cluster-alpha',
    [
      'apiVersion: v1',
      'kind: Config',
      'clusters:',
      '- cluster:',
      '    server: https://192.168.1.41:6443',
      '  name: alpha',
      'contexts:',
      '- context:',
      '    cluster: alpha',
      '    user: admin',
      '  name: admin@alpha',
      'current-context: admin@alpha',
      'users:',
      '- name: admin',
      '  user:',
      '    token: mock-token-not-real',
      '',
    ].join('\n'),
  ],
]);

// --- Cluster add-ons (GPU operators, docs/PLANS/kubernetes-gpu-operators.md) --

/**
 * Per-cluster add-on rows keyed by cluster id, mirroring the server: every
 * catalog entry exists (defaults synthesized for add-ons without a row yet)
 * and PUT is an optional patch. Seeded so the Clustering page shows a ready
 * NVIDIA operator on alpha and disabled defaults on beta.
 */
const mockAddonRows = new Map<string, ClusterAddonDTO[]>();

function defaultAddon(addonId: ClusterAddonID): ClusterAddonDTO {
  const nvidia = addonId === 'nvidia-gpu-operator';
  return {
    addon_id: addonId,
    enabled: false,
    driver_mode: nvidia ? 'preinstalled' : 'in-tree',
    status: 'disabled',
    gpu_capacity: 0,
    updated_at: ago(2 * DAY),
  };
}

/** Synthesize the full catalog for a cluster, reusing stored rows when present. */
function clusterAddons(id: string): ClusterAddonDTO[] {
  let rows = mockAddonRows.get(id);
  if (!rows) {
    rows = [defaultAddon('nvidia-gpu-operator'), defaultAddon('amd-gpu-operator')];
    mockAddonRows.set(id, rows);
  }
  return rows;
}

// Seed: alpha runs the NVIDIA operator against its #nvidia members (4 allocatable
// GPUs reported by the CP agent); beta has nothing enabled yet.
mockAddonRows.set('cluster-alpha', [
  {
    ...defaultAddon('nvidia-gpu-operator'),
    enabled: true,
    status: 'ready',
    status_message: 'gpu-operator released',
    gpu_capacity: 4,
  },
  defaultAddon('amd-gpu-operator'),
]);

// Two seeded clusters exercise the computed statuses (D6): alpha is ready
// (CP + worker both online, kubeconfig uploaded), beta is provisioning (its
// CP is still booting). "forming" is reachable through the mock mutations.
const seedClusters: ClusterDTO[] = [
  {
    id: 'cluster-alpha',
    name: 'alpha',
    status: 'ready', // recomputed on every read; seeded value matches members
    image_id: 'img-k8s',
    image_name: 'k8s',
    token_prefix: '7f2a',
    node_count: 2,
    cp_online: true,
    worker_ready: 1,
    has_kubeconfig: true,
    created_at: ago(2 * DAY),
  },
  {
    id: 'cluster-beta',
    name: 'beta',
    status: 'provisioning',
    image_id: 'img-k8s',
    image_name: 'k8s',
    token_prefix: '9c1e',
    node_count: 2,
    cp_online: false,
    worker_ready: 0,
    has_kubeconfig: false,
    created_at: ago(6 * HOUR),
  },
];

function mkHealth(): PXEHealth {
  const h: PXEHealth = {
    interface: 'enp3s0',
    ip_address: '192.168.1.50',
    tftp: { state: 'listening', addr: '0.0.0.0:69' },
    http: { state: 'reachable', addr: '0.0.0.0:8080' },
    bootloaders_bios: 'ready',
    bootloaders_uefi: 'ready',
    discovery_os: 'ready',
    default_image: 'ready',
    counters: { tftp_requests: 14, ipxe_scripts_served: 14, checkins: 6, ready_callbacks: 42 },
    recent_errors: [],
    option_66: '192.168.1.50',
    option_67_uefi: 'ipxe.efi',
    option_67_bios: 'undionly.kpxe',
    // Mixed-arch additions (dto.go PXEHealth omitempty fields).
    option_67_uefi_x86_64: 'ipxe-x86_64.efi',
    option_67_uefi_arm64: 'ipxe-arm64.efi',
    bootloaders_uefi_x86_64: 'ready',
    bootloaders_uefi_arm64: 'ready',
    discovery_os_by_arch: { x86_64: 'ready', arm64: 'ready' },
    default_image_by_arch: { x86_64: 'ready', arm64: 'ready' },
  };
  // Optional conflict scenario: open the app with ?ff_mock=conflict to render
  // the amber UDP/69 conflict state (health bar pill + PXE page warning box).
  if (typeof window !== 'undefined' && new URLSearchParams(window.location.search).get('ff_mock') === 'conflict') {
    h.tftp = {
      state: 'conflict',
      addr: '0.0.0.0:69',
      error: 'bind 0.0.0.0:69: address already in use — another listener (dnsmasq, pid 512) holds UDP/69',
    };
    h.recent_errors = [
      { time: ago(2 * MIN), message: 'TFTP: failed to bind UDP/69 — port conflict (see service health)' },
    ];
  }
  // Optional Head-Node Mode scenario: open the app with ?ff_mock=dhcp to
  // render the Built-In DHCP & Gateway panel, lease table and laptop access
  // helper (docs/DHCP_GATEWAY.md §6). Mirrors the real DTO: ip_address stays
  // the management IP; all cluster info lives under the dhcp key.
  if (typeof window !== 'undefined' && new URLSearchParams(window.location.search).get('ff_mock') === 'dhcp') {
    h.dhcp = {
      enabled: true,
      status: 'active',
      interface: 'enp2s0',
      cidr: '10.77.0.1/24',
      range_start: '10.77.0.50',
      range_end: '10.77.0.250',
      lease_time: '12h',
      nat_enabled: true,
      nat_status: 'active',
      upstream_interface: 'enp3s0',
      upstream_ip: '192.168.1.50',
      dns_address: '10.77.0.1:53',
      lease_count: 2,
      leases: [
        {
          mac: '52:54:00:1a:2b:01',
          ip: '10.77.0.51',
          hostname: 'node-01',
          expires_at: new Date(T0 + 11.5 * HOUR).toISOString(),
        },
        {
          mac: '52:54:00:3c:4d:02',
          ip: '10.77.0.52',
          expires_at: new Date(T0 + 6 * HOUR).toISOString(),
        },
      ],
    };
  }
  return h;
}

// ---------------------------------------------------------------------------
// Fixtures — selection preview (Changed true/false + every contract Reason)
// ---------------------------------------------------------------------------

interface PreviewTemplate {
  node_tags: string[];
  current_image?: string;
  next_image?: string;
  next_image_id?: string;
  score: number;
  reason: string;
  changed: boolean;
}

const previewTemplates: Record<string, PreviewTemplate> = {
  'node-01': {
    node_tags: ['#x86_64', '#nvidia', '#nvme'],
    current_image: 'gpu-ubuntu24',
    next_image: 'gpu-ubuntu24',
    next_image_id: 'img-gpu-ubuntu24',
    score: 30,
    reason: 'Score 30 (1 required tag + pri 20)',
    changed: false,
  },
  'node-02': {
    node_tags: ['#x86_64', '#nvidia'],
    current_image: 'default',
    next_image: 'gpu-ubuntu24',
    next_image_id: 'img-gpu-ubuntu24',
    score: 30,
    reason: 'Score 30 (1 required tag + pri 20)',
    changed: true,
  },
  'node-03': {
    node_tags: [],
    next_image: 'default',
    next_image_id: 'img-default',
    score: 0,
    reason: 'Fallback default',
    changed: false,
  },
  'node-04': {
    node_tags: ['#x86_64'],
    current_image: 'default',
    next_image: 'default',
    next_image_id: 'img-default',
    score: 0,
    reason: 'Fallback default',
    changed: false,
  },
  'node-05': {
    node_tags: ['#x86_64'],
    current_image: 'default',
    next_image: 'default',
    next_image_id: 'img-default',
    score: 0,
    reason: 'Fallback default',
    changed: false,
  },
  'node-06': {
    node_tags: ['#x86_64', '#amd', '#infiniband'],
    current_image: 'default',
    next_image: 'gpu-ubuntu24',
    next_image_id: 'img-gpu-ubuntu24',
    score: 0,
    reason: 'Pinned',
    changed: true,
  },
  'node-07': {
    node_tags: ['#arm64'],
    score: 0,
    reason: 'No eligible image',
    changed: false,
  },
  'node-08': {
    node_tags: ['#x86_64', '#k8s'],
    current_image: 'default',
    next_image: 'rocky9-min',
    next_image_id: 'img-rocky9-min',
    score: 15,
    reason: 'Score 15 (1 tag + pri 5)',
    changed: true,
  },
};

// ---------------------------------------------------------------------------
// Mock event feed (simulates GET /api/v1/events SSE)
// ---------------------------------------------------------------------------

const UNKNOWN_MACS = ['aa:bb:cc:dd:ee:f0', 'aa:bb:cc:dd:ee:f1', 'de:ad:00:be:ef:01'];

let eventSeq = 0;
const mkEvent = (partial: Omit<EventDTO, 'id'>): EventDTO => ({
  id: `evt-${++eventSeq}`,
  ...partial,
});

type MockListener = (e: EventDTO) => void;
const listeners = new Set<MockListener>();
/** Events queued by mock mutations (e.g. build progress), drained by the feed. */
const pendingEvents: EventDTO[] = [];
let feedTimer: ReturnType<typeof setTimeout> | null = null;

function emit(e: EventDTO) {
  for (const cb of listeners) cb(e);
}

/**
 * Subscribe to the simulated live feed. Starts a random-interval generator
 * (2.5–6s) producing realistic PXE/boot/build/error events, and drains the
 * mutation queue. Returns an unsubscribe function.
 */
export function subscribeMockEvents(cb: MockListener): () => void {
  listeners.add(cb);
  if (listeners.size === 1 && feedTimer === null) startFeed();
  return () => {
    listeners.delete(cb);
    if (listeners.size === 0 && feedTimer !== null) {
      clearTimeout(feedTimer);
      feedTimer = null;
    }
  };
}

function startFeed() {
  const rand = mulberry32(Date.now() & 0xffff);
  const tick = () => {
    // Drain queued mutation events first (build progress, sync results...).
    while (pendingEvents.length > 0) emit(pendingEvents.shift()!);
    // Otherwise emit one random ambient event.
    const macs = [...state.nodes.map((n) => n.mac), ...UNKNOWN_MACS];
    const mac = macs[Math.floor(rand() * macs.length)];
    const node = state.nodes.find((n) => n.mac === mac);
    const host = node?.hostname ?? mac;
    const building = state.images.find((i) => i.build_status === 'building');
    const roll = rand();
    let e: EventDTO;
    if (building && roll < 0.25) {
      e = mkEvent({
        type: 'build',
        time: new Date().toISOString(),
        image: building.name,
        message: `Image ${building.name}: ${['pushing layer', 'extracting /boot/vmlinuz', 'packing rootfs.squashfs', 'running initramfs hooks'][Math.floor(rand() * 4)]}`,
      });
    } else if (roll < 0.35) {
      e = mkEvent({
        type: 'error',
        time: new Date().toISOString(),
        mac: node ? undefined : mac,
        node_id: node?.id,
        message: rand() < 0.5
          ? `TFTP timeout from ${mac}`
          : `HTTP fetch failed for ${mac}: connection reset`,
      });
    } else if (roll < 0.6) {
      e = mkEvent({
        type: 'tftp',
        time: new Date().toISOString(),
        mac: node ? undefined : mac,
        node_id: node?.id,
        message: `PXE request from ${mac} — serving iPXE script`,
      });
    } else if (roll < 0.75) {
      e = mkEvent({
        type: 'discovery',
        time: new Date().toISOString(),
        mac: node ? undefined : mac,
        node_id: node?.id,
        message: `Discovery OS booting for ${mac} — hardware scan starting`,
      });
    } else if (roll < 0.88) {
      e = mkEvent({
        type: 'boot',
        time: new Date().toISOString(),
        node_id: node?.id,
        mac: node ? undefined : mac,
        image: building?.name ?? 'default',
        message: `${host} fetching rootfs.squashfs`,
      });
    } else if (roll < 0.96) {
      e = mkEvent({
        type: 'online',
        time: new Date().toISOString(),
        node_id: node?.id,
        mac: node ? undefined : mac,
        image: node?.last_booted_image_name,
        message: `${host} ready — heartbeat OK`,
      });
    } else {
      e = mkEvent({
        type: 'offline',
        time: new Date().toISOString(),
        node_id: node?.id,
        mac: node ? undefined : mac,
        message: `${host} missed heartbeats (>90s) — marked offline`,
      });
    }
    emit(e);
    feedTimer = setTimeout(tick, 2500 + rand() * 3500);
  };
  feedTimer = setTimeout(tick, 1200);
}

// ---------------------------------------------------------------------------
// Mutable mock state + API surface (mirrors client.ts exactly)
// ---------------------------------------------------------------------------

const state = {
  nodes: seedNodes,
  images: seedImages,
  repos: seedRepos,
  clusters: seedClusters,
  plugins: seedPlugins,
  health: mkHealth(),
  settings: seedSettings,
  time: seedTimeSettings,
  unlocker: seedUnlockerStatus,
};

/** Write-only mock BMC secrets; never included in a NodeDTO response. */
const bmcPasswords = new Map<string, string>();

let idSeq = 100;
const nextId = (prefix: string) => `${prefix}-${++idSeq}`;
const nowISO = () => new Date().toISOString();

// --- Portable inventory fixtures ------------------------------------------------

interface MockInventoryEntry {
  mac: string;
  hostname: string;
  manualTags: string[];
  pinnedImage: string;
  disabled: boolean;
  bmc: { ip: string; user: string; password: string };
}

function mockScalar(raw: string): string {
  const value = raw.trim();
  if (value.length >= 2 && ((value.startsWith('"') && value.endsWith('"')) || (value.startsWith("'") && value.endsWith("'")))) {
    return value.slice(1, -1);
  }
  return value;
}

function mockList(raw: string): string[] {
  const value = raw.trim();
  if (!value.startsWith('[') || !value.endsWith(']')) return [];
  const inner = value.slice(1, -1).trim();
  return inner ? inner.split(',').map((item) => mockScalar(item)) : [];
}

function mockMAC(raw: string): string | null {
  const digits = raw.replace(/[^0-9a-fA-F]/g, '').toLowerCase();
  if (digits.length !== 12 || !/^[0-9a-f]{12}$/.test(digits)) return null;
  return digits.match(/.{2}/g)!.join(':');
}

function mockTags(tags: string[]): string[] {
  return [...new Set(tags.map((tag) => {
    const normalized = tag.trim().toLowerCase();
    return normalized ? (normalized.startsWith('#') ? normalized : `#${normalized}`) : '';
  }).filter(Boolean))];
}

function mockSameTags(a: string[], b: string[]): boolean {
  const left = [...a].sort();
  const right = [...b].sort();
  return left.length === right.length && left.every((tag, index) => tag === right[index]);
}

/** Mirror core.SelectDesiredImage for inventory import and node mutations. */
function mockDesiredImage(tags: string[], arch: string, pinnedID: string): ImageDTO | undefined {
  const tagSet = new Set(tags.map((tag) => tag.trim().toLowerCase()));
  const selectable = (img: ImageDTO) => img.build_status === 'ready' || img.build_status === 'pending' || img.build_status === 'building';
  if (pinnedID) {
    const pinned = state.images.find((img) => img.id === pinnedID);
    if (pinned && selectable(pinned)) return pinned;
  }

  let best: ImageDTO | undefined;
  let bestScore = 0;
  let bestMatched = 0;
  for (const img of state.images) {
    if (!img.enabled || img.arch !== arch || !selectable(img)) continue;
    let matched = 0;
    let eligible = true;
    for (const required of img.tags) {
      const present = tagSet.has(required.tag.trim().toLowerCase());
      if (required.required && !present) {
        eligible = false;
        break;
      }
      if (present) matched += 1;
    }
    if (!eligible || (matched === 0 && !img.is_default)) continue;
    const score = matched * 10 + img.priority;
    const updated = Date.parse(img.updated_at);
    const bestUpdated = best ? Date.parse(best.updated_at) : 0;
    if (!best || score > bestScore ||
      (score === bestScore && matched > bestMatched) ||
      (score === bestScore && matched === bestMatched && img.priority > best.priority) ||
      (score === bestScore && matched === bestMatched && img.priority === best.priority && updated > bestUpdated) ||
      (score === bestScore && matched === bestMatched && img.priority === best.priority && updated === bestUpdated && img.is_default && !best.is_default)) {
      best = img;
      bestScore = score;
      bestMatched = matched;
    }
  }
  return best;
}

/** Bind matching pending names without displacing an explicit concrete pin. */
function resolveMockPendingPins(img: ImageDTO) {
  for (const node of state.nodes) {
    if (node.pending_pinned_image === img.name && !node.pinned_image_id) {
      node.pinned_image_id = img.id;
      node.pinned_image_name = img.name;
      node.pending_pinned_image = undefined;
    }
  }
  const activeDemand = state.nodes.some((node) => node.pinned_image_id === img.id && node.status !== 'disabled');
  if (activeDemand) ensureOnDemandBuild(img, `pending inventory pin resolved for ${img.name}`);
}

function parseMockInventory(text: string): { entries: MockInventoryEntry[]; errors: InventoryImportResultDTO['errors'] } {
  const entries: MockInventoryEntry[] = [];
  const errors: InventoryImportResultDTO['errors'] = [];
  let current: MockInventoryEntry | null = null;
  let inManualTags = false;
  let version = 0;
  for (const line of text.split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed || trimmed.startsWith('#') || trimmed === 'nodes:') continue;
    const versionMatch = line.match(/^version:\s*(.+)$/);
    if (versionMatch) {
      version = Number(mockScalar(versionMatch[1]));
      continue;
    }
    const nodeStart = line.match(/^\s*-\s+mac:\s*(.+)$/);
    if (nodeStart) {
      current = { mac: mockScalar(nodeStart[1]), hostname: '', manualTags: [], pinnedImage: '', disabled: false, bmc: { ip: '', user: '', password: '' } };
      entries.push(current);
      inManualTags = false;
      continue;
    }
    if (line.trim() === '-') {
      current = { mac: '', hostname: '', manualTags: [], pinnedImage: '', disabled: false, bmc: { ip: '', user: '', password: '' } };
      entries.push(current);
      inManualTags = false;
      continue;
    }
    if (!current) continue;
    const field = line.match(/^\s+(mac|hostname|manual_tags|pinned_image|disabled|bmc|ip|user|password):\s*(.*)$/);
    if (field) {
      const [, key, raw] = field;
      if (key === 'bmc') {
        inManualTags = false;
        continue;
      }
      if (key === 'manual_tags') {
        inManualTags = !raw.trim().startsWith('[');
        current.manualTags = raw.trim().startsWith('[') ? mockList(raw) : [];
        continue;
      }
      inManualTags = false;
      const value = mockScalar(raw);
      if (key === 'mac') current.mac = value;
      else if (key === 'hostname') current.hostname = value;
      else if (key === 'pinned_image') current.pinnedImage = value;
      else if (key === 'disabled') current.disabled = value === 'true';
      else if (key === 'ip') current.bmc.ip = value;
      else if (key === 'user') current.bmc.user = value;
      else if (key === 'password') current.bmc.password = value;
      continue;
    }
    const tag = line.match(/^\s*-\s+(.+)$/);
    if (tag && inManualTags) current.manualTags.push(mockScalar(tag[1]));
  }
  if (version !== 1) errors.push({ field: 'version', message: `unsupported inventory version ${version}; expected 1` });
  const seen = new Set<string>();
  for (const entry of entries) {
    const mac = mockMAC(entry.mac);
    if (!mac) {
      errors.push({ mac: entry.mac, field: 'mac', message: 'invalid MAC address' });
      continue;
    }
    if (seen.has(mac)) errors.push({ mac, field: 'mac', message: 'duplicate MAC address in inventory' });
    seen.add(mac);
    entry.mac = mac;
    entry.manualTags = mockTags(entry.manualTags);
    if (
      entry.bmc.ip &&
      !/^(?:\d{1,3}\.){3}\d{1,3}$|^[0-9a-fA-F:]+$|^(?=.{1,253}$)(?=.*[a-zA-Z])[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*\.?$/.test(
        entry.bmc.ip,
      )
    ) {
      errors.push({ mac, field: 'bmc.ip', message: 'BMC ip must be a valid IP address, hostname, or empty' });
    }
  }
  return { entries, errors };
}

function mockInventoryYAML(includePasswords: boolean): Blob {
  const lines = ['# FastFarm Node Inventory Export', 'version: 1'];
  const nodes = [...state.nodes].sort((a, b) => a.mac.localeCompare(b.mac));
  if (nodes.length === 0) lines.push('nodes: []');
  else lines.push('nodes:');
  const quote = (value: string) => JSON.stringify(value);
  for (const node of nodes) {
    lines.push(`  - mac: ${quote(node.mac)}`);
    if (node.hostname) lines.push(`    hostname: ${quote(node.hostname)}`);
    const tags = mockTags(node.manual_tags).sort();
    if (tags.length) {
      lines.push('    manual_tags:');
      for (const tag of tags) lines.push(`      - ${quote(tag)}`);
    }
    const image = state.images.find((candidate) => candidate.id === node.pinned_image_id);
    const pin = image?.name ?? node.pending_pinned_image;
    if (pin) lines.push(`    pinned_image: ${quote(pin)}`);
    lines.push(`    disabled: ${node.status === 'disabled'}`);
    const password = includePasswords ? bmcPasswords.get(node.id) ?? '' : '';
    if (node.bmc_ip || node.bmc_user || password) {
      lines.push('    bmc:');
      if (node.bmc_ip) lines.push(`      ip: ${quote(node.bmc_ip)}`);
      if (node.bmc_user) lines.push(`      user: ${quote(node.bmc_user)}`);
      if (password) lines.push(`      password: ${quote(password)}`);
    }
  }
  return new Blob([`${lines.join('\n')}\n`], { type: 'application/yaml' });
}

function mockImportInventory(text: string, dryRun: boolean): InventoryImportResultDTO {
  const parsed = parseMockInventory(text);
  const result: InventoryImportResultDTO = {
    dry_run: dryRun,
    created: 0,
    updated: 0,
    unchanged: 0,
    builds_queued: [],
    warnings: [],
    errors: parsed.errors,
    nodes: [],
  };
  if (result.errors.length) return result;
  const builds = new Set<string>();
  for (const entry of parsed.entries) {
    const existing = state.nodes.find((node) => node.mac === entry.mac);
    const image = state.images.find((candidate) => candidate.name === entry.pinnedImage);
    const autoTags = existing?.auto_tags ?? [];
    const manualTags = mockTags(entry.manualTags).filter((tag) => !autoTags.includes(tag));
    const pinnedID = image?.id ?? '';
    const pending = !image && entry.pinnedImage ? entry.pinnedImage : '';
    const status: NodeDTO['status'] = entry.disabled
      ? 'disabled'
      : existing?.status === 'disabled'
        ? existing.arch
          ? 'offline'
          : 'discovering'
        : existing?.status ?? 'discovering';
    const changed = !existing ||
      (existing.hostname ?? '') !== entry.hostname ||
      (existing.bmc_ip ?? '') !== entry.bmc.ip ||
      (existing.bmc_user ?? '') !== entry.bmc.user ||
      (existing.pinned_image_id ?? '') !== pinnedID ||
      (existing.pending_pinned_image ?? '') !== pending ||
      !mockSameTags(existing.manual_tags, manualTags) ||
      (!!entry.bmc.password && (bmcPasswords.get(existing.id) ?? '') !== entry.bmc.password) ||
      status !== existing.status;
    const action = !existing ? 'create' : changed ? 'update' : 'unchanged';
    result[action === 'create' ? 'created' : action === 'update' ? 'updated' : 'unchanged'] += 1;
    result.nodes.push({ mac: entry.mac, action, hostname: entry.hostname || undefined, pinned_image: entry.pinnedImage || undefined, pending_pin: !!pending });
    if (pending) result.warnings.push({ mac: entry.mac, field: 'pinned_image', message: `image "${pending}" does not exist yet; pin saved as pending` });
    const desired = mockDesiredImage([...autoTags, ...manualTags], existing?.arch ?? '', pinnedID);
    if (desired?.build_status === 'pending' && desired.source !== 'builtin' && status !== 'disabled') builds.add(desired.name);

    if (!dryRun && action !== 'unchanged') {
      const node = existing ?? mkNode({ id: nextId('node'), mac: entry.mac, status, arch: '' });
      if (!existing) state.nodes.push(node);
      node.hostname = entry.hostname || undefined;
      node.status = status;
      node.bmc_ip = entry.bmc.ip || undefined;
      node.bmc_user = entry.bmc.user || undefined;
      node.pinned_image_id = pinnedID || undefined;
      node.pinned_image_name = image?.name;
      node.pending_pinned_image = pending || undefined;
      node.manual_tags = manualTags;
      refreshTags(node);
      if (entry.bmc.password) {
        bmcPasswords.set(node.id, entry.bmc.password);
        node.has_bmc_password = true;
      } else if (!existing) {
        bmcPasswords.delete(node.id);
        node.has_bmc_password = false;
      }
    }
  }
  // Queue only after the complete preview has been computed, so an early
  // build cannot change the selection or counts of later entries.
  if (!dryRun) {
    for (const name of builds) {
      const img = state.images.find((candidate) => candidate.name === name);
      if (img) ensureOnDemandBuild(img, `inventory import ${name}`);
    }
  }
  result.builds_queued = [...builds].sort();
  return result;
}

/** Recompute a node's derived tag list from auto+manual. */
function refreshTags(n: NodeDTO) {
  n.tags = [...new Set([...n.auto_tags, ...n.manual_tags])];
}

/** Mirrors core.ClockSkewThresholdMS (internal/core/dto.go). */
const CLOCK_SKEW_THRESHOLD_MS = 2000;

/**
 * mkClockRow derives one Time-page row from a fixture node, mirroring
 * internal/core's ClockSynced/ClockIssues (internal/core/clock.go) against
 * the seeded cluster default timezone.
 */
function mkClockRow(n: NodeDTO): NodeClockDTO {
  const reported = n.clock_offset_ms !== undefined;
  const offset = n.clock_offset_ms ?? 0;
  const synced = reported && Math.abs(offset) <= CLOCK_SKEW_THRESHOLD_MS;
  const issues: string[] = [];
  if (reported && !synced) {
    issues.push(`clock skew ${offset > 0 ? '+' : ''}${offset}ms exceeds ±${CLOCK_SKEW_THRESHOLD_MS}ms`);
  }
  const defaultTZ = state.time.default_tz;
  const tz = n.clock_tz ?? '';
  if (defaultTZ !== '' && tz !== '' && tz !== defaultTZ) {
    issues.push(`timezone ${tz} differs from cluster default ${defaultTZ}`);
  }
  if (n.rtc_utc === false && (tz === '' || tz === 'UTC' || defaultTZ === 'UTC')) {
    issues.push('hardware RTC kept in local time while the OS runs UTC — clock may jump on reboot');
  }
  return {
    id: n.id,
    mac: n.mac,
    hostname: n.hostname,
    status: n.status,
    reboot_requested: n.reboot_requested,
    reported,
    offset_ms: n.clock_offset_ms,
    tz: n.clock_tz,
    rtc_utc: n.rtc_utc,
    synced,
    issues,
    last_seen_at: n.last_seen_at,
  };
}

/** Mirrors core.ClockSkewWarning (§9.2 K8s clock-skew preflight). */
function clockWarningFor(n: NodeDTO): string | undefined {
  if (n.clock_offset_ms === undefined || Math.abs(n.clock_offset_ms) <= CLOCK_SKEW_THRESHOLD_MS) {
    return undefined;
  }
  const off = n.clock_offset_ms;
  return `node clock is ${off > 0 ? '+' : ''}${off}ms off the FastFarm UTC reference — ` +
    'significant skew may disrupt etcd quorum or TLS certificate validation';
}

function findImageOrThrow(id: string): ImageDTO {
  const img = state.images.find((i) => i.id === id);
  if (!img) throw new Error(`image ${id} not found`);
  return img;
}

function findClusterOrThrow(id: string): ClusterDTO {
  const c = state.clusters.find((x) => x.id === id);
  if (!c) throw new Error(`cluster ${id} not found`);
  return c;
}

/**
 * Recompute a cluster's derived liveness from member node state — mirrors
 * store.ClusterLiveness (D6): the CP needs an online OS heartbeat, live k8s
 * readiness, and kubeconfig; workers count only when both OS and k8s are ready.
 */
function refreshCluster(c: ClusterDTO) {
  const members = state.nodes.filter((n) => n.cluster_id === c.id);
  const workers = members.filter((n) => n.cluster_role === 'worker');
  c.node_count = members.length;
  c.has_kubeconfig = mockKubeconfigs.has(c.id);
  c.cp_online = c.has_kubeconfig && members.some(
    (n) => n.cluster_role === 'control-plane' && n.status === 'online' && n.k8s_ready === true,
  );
  c.worker_ready = workers.filter((n) => n.status === 'online' && n.k8s_ready === true).length;
  // GPU-tagged member counts (Slice B D4; server mirrors AllClusterGPUCounts):
  // omitted when zero, matching the dto omitempty contract.
  const nv = members.filter((n) => n.tags.includes('#nvidia')).length;
  const amd = members.filter((n) => n.tags.includes('#amd')).length;
  if (nv > 0) c.nvidia_nodes = nv;
  else delete c.nvidia_nodes;
  if (amd > 0) c.amd_nodes = amd;
  else delete c.amd_nodes;
  c.addons = clone(clusterAddons(c.id));
  if (c.node_count === 0 || !c.cp_online) c.status = 'provisioning';
  else if (workers.length === c.worker_ready) c.status = 'ready';
  else c.status = 'forming';
}

const runningBuilds = new Set<string>();
const queuedBuilds = state.images.filter((img) => img.build_queued).map((img) => img.id);

/** Apply the same computed update flag as the server's ImageDTO mapper. */
function imageResponse(img: ImageDTO): ImageDTO {
  const result = clone(img);
  result.update_available =
    result.source === 'git' &&
    result.build_status === 'ready' &&
    !!result.git_commit &&
    !!result.built_commit &&
    result.git_commit !== result.built_commit
      ? true
      : undefined;
  return result;
}

/** Start the oldest waiting mock build after the active build completes. */
function startNextQueuedBuild() {
  if (state.images.some((i) => i.build_status === 'building') || runningBuilds.size > 0) return;
  let next: ImageDTO | undefined;
  while (queuedBuilds.length > 0 && !next) {
    const id = queuedBuilds.shift()!;
    const candidate = state.images.find((img) => img.id === id);
    if (candidate?.build_queued) next = candidate;
  }
  if (!next) return;
  next.build_queued = undefined;
  next.build_status = 'building';
  next.updated_at = nowISO();
  seedBuildLogs.set(next.id, '');
  pendingEvents.push(
    mkEvent({ type: 'build', time: nowISO(), image: next.name, message: `Build started: ${next.name}` }),
  );
  scheduleBuild(next);
}

/** The seeded building row has no timer until the first queued interaction. */
function scheduleActiveBuild() {
  const active = state.images.find((i) => i.build_status === 'building' && !runningBuilds.has(i.id));
  if (active) scheduleBuild(active);
}

function queueWaitingBuild(img: ImageDTO) {
  if (!img.build_queued) queuedBuilds.push(img.id);
  img.build_queued = true;
  img.updated_at = nowISO();
}

/** Simulate the same single-worker FIFO transitions as builder.Queue. */
function ensureOnDemandBuild(img: ImageDTO, reason: string) {
  if (img.build_status !== 'pending' || img.source === 'builtin' || img.build_queued) return;
  scheduleActiveBuild();
  const busy = state.images.some((i) => i.build_status === 'building') || runningBuilds.size > 0;
  if (busy) {
    queueWaitingBuild(img);
    pendingEvents.push(
      mkEvent({
        type: 'build',
        time: nowISO(),
        image: img.name,
        message: `On-demand build queued for ${img.name} (${reason})`,
      }),
    );
    return;
  }
  img.build_status = 'building';
  img.updated_at = nowISO();
  pendingEvents.push(
    mkEvent({
      type: 'build',
      time: nowISO(),
      image: img.name,
      message: `On-demand build started for ${img.name} (${reason})`,
    }),
  );
  scheduleBuild(img);
}

function scheduleBuild(img: ImageDTO) {
  if (runningBuilds.has(img.id)) return;
  runningBuilds.add(img.id);
  const lines = [
    `[builder] queueing build ${img.name} (source=${img.source})`,
    `[builder] fetching definition (${img.oci_ref ?? img.containerfile_path ?? 'inline'})`,
    '[buildah] STEP 1/6: FROM docker.io/library/alpine:3.20',
    '[buildah] STEP 2/6: RUN apk add --no-cache linux-hardened dracut',
    '[buildah] STEP 3/6: COPY rootfs-overlay/ /',
    '[builder] extracting /boot/vmlinuz + initrd from rootfs',
    '[builder] packing rootfs → rootfs.squashfs (zstd, level 19)',
    `[builder] build complete: ${img.name} ready`,
  ];
  let step = 0;
  const timer = setInterval(() => {
    if (!state.images.includes(img)) {
      clearInterval(timer);
      runningBuilds.delete(img.id);
      startNextQueuedBuild();
      return;
    }
    if (step < lines.length) {
      const line = lines[step++];
      const existingLog = seedBuildLogs.get(img.id) ?? '';
      seedBuildLogs.set(img.id, `${existingLog}${existingLog ? '\n' : ''}${line}`);
      pendingEvents.push(
        mkEvent({ type: 'build', time: nowISO(), image: img.name, message: `Image ${img.name}: ${line.replace('[builder] ', '').replace('[buildah] ', '')}` }),
      );
    }
    if (step >= lines.length) {
      clearInterval(timer);
      runningBuilds.delete(img.id);
      img.build_status = 'ready';
      img.build_queued = undefined;
      if (img.git_commit) img.built_commit = img.git_commit;
      img.update_available = undefined;
      img.updated_at = nowISO();
      seedBuildLogs.set(img.id, `${seedBuildLogs.get(img.id) ?? ''}\n[builder] atomic swap → /data/images/${img.id}/`);
      pendingEvents.push(
        mkEvent({ type: 'build', time: nowISO(), image: img.name, message: `Build complete: ${img.name} is ready` }),
      );
      startNextQueuedBuild();
    }
  }, 1600);
}

// ---------------------------------------------------------------------------
// Mock server log ring (simulates internal/logring + GET /api/v1/logs)
// ---------------------------------------------------------------------------

/** Mirrors internal/logring Capacity — the mock ring evicts past this. */
const LOG_RING_CAP = 2000;

let logSeq = 0;
/** Fixture: pretend 137 lines were evicted since startup so the Logs page's
 * eviction notice renders in mock mode (a real ring starts at 0). */
let logEvicted = 137;
const logRing: LogLine[] = [];

function pushLogLine(text: string, at?: string) {
  logRing.push({ seq: ++logSeq, time: at ?? nowISO(), text });
  if (logRing.length > LOG_RING_CAP) {
    logRing.shift();
    logEvicted++;
  }
}

/**
 * Seed a plausible recent history in the shapes the real server tees
 * (docs/PLANS/logs-page.md Track B): the startup default-image build output,
 * then a few warning/error lines matching real call sites. Oldest first.
 */
function seedLogRing() {
  const story: Array<[number, string]> = [
    [
      12 * MIN,
      'default-image: $ buildah bud -t fastfarm/default-image:latest -f /opt/fastfarm/default-image/Containerfile /opt/fastfarm/default-image',
    ],
    [11.5 * MIN, 'default-image: STEP 2/8: RUN apk add --no-cache linux-hardened dracut busybox-initscripts'],
    [11 * MIN, 'default-image: STEP 6/8: COPY fastfarm-agent /usr/local/bin/'],
    [10.5 * MIN, 'default-image: COMMIT fastfarm/default-image:latest'],
    [
      10 * MIN,
      'default-image: $ mksquashfs /var/lib/containers/storage/vfs/dir/x2/rootfs /data/images/default/rootfs.squashfs -comp zstd -Xcompression-level 19',
    ],
    [9.5 * MIN, 'default-image: parallel mksquashfs: 218 MiB / 218 MiB'],
    [9.4 * MIN, 'default-image: build complete → /data/images/default/ (vmlinuz + initrd + rootfs.squashfs)'],
    [8 * MIN, 'fastfarm: warning: git sync: get "https://github.com/fastfarm/node-defs": context deadline exceeded'],
    [6 * MIN, 'api: sse marshal: write tcp 192.168.1.253:9090->192.168.1.40:51234: broken pipe'],
    [3 * MIN, 'fastfarm: tftp: read udp 192.168.1.253:69->192.168.1.41:59312: i/o timeout'],
    [90_000, 'fastfarm: warning: git sync: get "https://github.com/fastfarm/node-defs": dial tcp: lookup timed out'],
    [30_000, 'api: sse marshal: write tcp 192.168.1.253:9090->192.168.1.42:51870: broken pipe'],
  ];
  for (const [ms, text] of story) pushLogLine(text, ago(ms));
}
seedLogRing();

let logFeedTimer: ReturnType<typeof setTimeout> | null = null;

/**
 * Ambient log generator (mock mode only), started on the first listLogs
 * call. Emits one line every 3–5.5s from the same shapes the real server
 * tees — build progress while an image builds, plus the occasional TFTP
 * timeout / SSE write error / git sync warning — so the Logs page tail stays
 * alive. Runs for the module lifetime (like the event feed timer).
 */
function startLogFeed() {
  if (logFeedTimer !== null) return;
  const rand = mulberry32((Date.now() & 0xffff) ^ 0x5eed);
  const steps = [
    'STEP 2/6: RUN apk add --no-cache linux-hardened dracut',
    'STEP 4/6: COPY rootfs-overlay/ /',
    'extracting /boot/vmlinuz + initrd from rootfs',
    'packing rootfs → rootfs.squashfs (zstd, level 19)',
  ];
  const port = () => 50_000 + Math.floor(rand() * 15_000);
  const tick = () => {
    const building = state.images.find((i) => i.build_status === 'building');
    const roll = rand();
    if (building && roll < 0.55) {
      pushLogLine(`build ${building.id}: ${steps[Math.floor(rand() * steps.length)]}`);
    } else if (roll < 0.7) {
      const mac = UNKNOWN_MACS[Math.floor(rand() * UNKNOWN_MACS.length)];
      pushLogLine(`fastfarm: tftp: read udp 192.168.1.253:69->${mac}:${port()}: i/o timeout`);
    } else if (roll < 0.85) {
      pushLogLine(`api: sse marshal: write tcp 192.168.1.253:9090->192.168.1.${20 + Math.floor(rand() * 60)}:${port()}: broken pipe`);
    } else {
      pushLogLine('fastfarm: warning: git sync: get "https://github.com/fastfarm/node-defs": context deadline exceeded');
    }
    logFeedTimer = setTimeout(tick, 3000 + rand() * 2500);
  };
  logFeedTimer = setTimeout(tick, 1500);
}

export const mockApi = {
  // --- Nodes -------------------------------------------------------------
  async listNodes(): Promise<NodeListResponse> {
    await delay();
    // List endpoints return summaries; hardware is included for nodes that
    // have a report (contract allows it on NodeDTO; the drawer re-fetches the
    // full record regardless).
    return clone({ nodes: state.nodes });
  },

  async getNode(id: string): Promise<NodeDTO> {
    await delay();
    const n = state.nodes.find((x) => x.id === id);
    if (!n) throw new Error(`node ${id} not found`);
    return clone(n);
  },

  async patchNode(id: string, patch: PatchNodeRequest): Promise<NodeDTO> {
    await delay();
    const n = state.nodes.find((x) => x.id === id);
    if (!n) throw new Error(`node ${id} not found`);
    if (patch.hostname !== undefined) n.hostname = patch.hostname;
    if (patch.status !== undefined) {
      if (n.status === 'disabled' && patch.status !== 'disabled' && patch.status !== 'discovering') {
        throw new Error(`core: invalid node status transition: ${n.status} → ${patch.status}`);
      }
      n.status = patch.status;
      if (n.status !== 'online') n.reboot_requested = false;
    }
    if (patch.pinned_image_id !== undefined) {
      n.pinned_image_id = patch.pinned_image_id || undefined;
      const img = state.images.find((i) => i.id === patch.pinned_image_id);
      n.pinned_image_name = img?.name;
      if (patch.pending_pinned_image === undefined) n.pending_pinned_image = undefined;
    }
    if (patch.pending_pinned_image !== undefined) {
      n.pending_pinned_image = patch.pending_pinned_image || undefined;
    }
    if (patch.manual_tags !== undefined) {
      n.manual_tags = [...new Set(patch.manual_tags.map((t) => t.toLowerCase()))];
      refreshTags(n);
    }
    if (patch.bmc_ip !== undefined) n.bmc_ip = patch.bmc_ip;
    if (patch.bmc_user !== undefined) n.bmc_user = patch.bmc_user;
    if (patch.unlocker_tx_ini !== undefined) {
      n.unlocker_tx_ini = patch.unlocker_tx_ini.trim() || undefined;
    }
    if (patch.bmc_password !== undefined) {
      if (patch.bmc_password === '') {
        bmcPasswords.delete(id);
        n.has_bmc_password = false;
      } else {
        bmcPasswords.set(id, patch.bmc_password);
        n.has_bmc_password = true;
      }
    }
    if ((patch.pinned_image_id !== undefined || patch.manual_tags !== undefined) && n.status !== 'disabled') {
      const desired = mockDesiredImage(n.tags, n.arch, n.pinned_image_id ?? '');
      if (desired) ensureOnDemandBuild(desired, `node pin ${n.mac}`);
    }
    return clone(n);
  },

  async rebootNode(id: string): Promise<NodeDTO> {
    await delay();
    const n = state.nodes.find((x) => x.id === id);
    if (!n) throw new Error(`node ${id} not found`);
    if (n.status !== 'online') throw new Error(`in-band reboot requires an online node (current status: ${n.status})`);
    n.reboot_requested = true;
    return clone(n);
  },

  async cancelNodeReboot(id: string): Promise<NodeDTO> {
    await delay();
    const n = state.nodes.find((x) => x.id === id);
    if (!n) throw new Error(`node ${id} not found`);
    n.reboot_requested = false;
    return clone(n);
  },

  async deleteNode(id: string): Promise<void> {
    await delay();
    state.nodes = state.nodes.filter((n) => n.id !== id);
    bmcPasswords.delete(id);
  },

  // --- Portable node inventory -------------------------------------------------
  async exportInventory(includeBMCPasswords = false): Promise<Blob> {
    await delay();
    return mockInventoryYAML(includeBMCPasswords);
  },

  async importInventory(yamlText: string, dryRun: boolean): Promise<InventoryImportResultDTO> {
    await delay();
    return mockImportInventory(yamlText, dryRun);
  },

  // --- Companion plugins ---------------------------------------------------
  async listPlugins(): Promise<PluginListResponse> {
    await delay();
    return clone({ plugins: state.plugins });
  },

  async deletePlugin(name: string): Promise<void> {
    await delay();
    state.plugins = state.plugins.filter((plugin) => plugin.name !== name);
  },

  async runPluginAction(
    name: string,
    capability: string,
    body: PluginActionRequest,
  ): Promise<PluginActionResponse> {
    await delay();
    const plugin = state.plugins.find((item) => item.name === name);
    if (!plugin) throw new Error(`plugin ${name} not found`);
    const action = plugin.capabilities.find((item) => item.id === capability);
    if (!action) throw new Error(`capability ${capability} not found on plugin ${name}`);
    if (plugin.status === 'offline') throw new Error(`Plugin ${name} is offline`);
    if (action.scope === 'node' && !body.node_id && !body.mac) {
      throw new Error('node_id or mac is required for a node-scoped plugin action');
    }
    const extra = body.extra ?? {};
    for (const param of action.params ?? []) {
      const value = extra[param.name];
      if (param.required && (value === undefined || value === null || value === '')) {
        throw new Error(`required plugin parameter ${param.name} is missing`);
      }
    }
    return {
      status: 'ok',
      detail: `${action.label} completed via ${name}`,
    };
  },

  // --- Images -------------------------------------------------------------
  async listImages(): Promise<{ images: ImageDTO[] }> {
    await delay();
    return { images: state.images.map(imageResponse) };
  },

  async createImage(req: CreateImageRequest): Promise<ImageDTO> {
    await delay();
    if (!req.name?.trim()) throw new Error('image name is required');
    if (!req.oci_ref && !req.containerfile) throw new Error('exactly one of oci_ref or containerfile is required');
    if (state.images.some((i) => i.name === req.name)) throw new Error(`image name "${req.name}" already exists`);
    const img: ImageDTO = {
      id: nextId('img'),
      name: req.name.trim(),
      arch: req.arch ?? 'x86_64',
      source: 'ui',
      oci_ref: req.oci_ref || undefined,
      containerfile_path: req.containerfile ? `images/${req.name.trim()}/Containerfile` : undefined,
      build_status: 'pending',
      kernel_args: req.kernel_args || undefined,
      tags: (req.tags ?? []).map((t) => ({ tag: t.tag.toLowerCase(), required: t.required })),
      priority: req.priority ?? 0,
      is_default: req.is_default ?? false,
      is_diagnostics: false,
      enabled: req.enabled ?? true,
      updated_at: nowISO(),
    };
    if (img.is_default) state.images.forEach((i) => (i.is_default = false));
    state.images.push(img);
    const response = clone(img);
    resolveMockPendingPins(img);
    return response;
  },

  async updateImage(id: string, patch: UpdateImageRequest): Promise<ImageDTO> {
    await delay();
    const img = findImageOrThrow(id);
    const previousName = img.name;
    if (patch.name !== undefined) img.name = patch.name;
    if (patch.arch !== undefined) img.arch = patch.arch;
    if (patch.oci_ref !== undefined) img.oci_ref = patch.oci_ref || undefined;
    if (patch.containerfile !== undefined) img.containerfile_path = patch.containerfile || undefined;
    if (patch.tags !== undefined) img.tags = patch.tags.map((t) => ({ tag: t.tag.toLowerCase(), required: t.required }));
    if (patch.priority !== undefined) img.priority = patch.priority;
    if (patch.kernel_args !== undefined) img.kernel_args = patch.kernel_args || undefined;
    if (patch.is_default !== undefined) {
      img.is_default = patch.is_default;
      if (patch.is_default) state.images.forEach((i) => (i.is_default = i.id === id));
    }
    if (patch.enabled !== undefined) img.enabled = patch.enabled;
    img.updated_at = nowISO();
    const response = clone(img);
    if (previousName !== img.name) resolveMockPendingPins(img);
    return response;
  },

  async deleteImage(id: string): Promise<void> {
    await delay();
    const img = findImageOrThrow(id);
    if (img.is_default) throw new Error('the default image cannot be deleted');
    state.images = state.images.filter((i) => i.id !== id);
    // Store cascades: nodes that pinned/last-booted it get references cleared.
    for (const n of state.nodes) {
      if (n.pinned_image_id === id) {
        n.pinned_image_id = undefined;
        n.pinned_image_name = undefined;
      }
      if (n.last_booted_image_id === id) {
        n.last_booted_image_id = undefined;
        n.last_booted_image_name = undefined;
      }
    }
  },

  async buildImage(id: string): Promise<ImageDTO> {
    await delay();
    const img = findImageOrThrow(id);
    if (img.source === 'builtin') throw new Error('built-in images ship prebuilt and cannot be rebuilt');
    if (img.build_status === 'building' || img.build_queued) {
      throw new Error(`build for ${img.name} is already active or queued`);
    }
    scheduleActiveBuild();
    const busy = state.images.some((i) => i.build_status === 'building') || runningBuilds.size > 0;
    if (busy) {
      // A waiting rebuild must not discard the currently working artifacts.
      queueWaitingBuild(img);
      pendingEvents.push(
        mkEvent({ type: 'build', time: nowISO(), image: img.name, message: `Build queued for ${img.name}` }),
      );
      return imageResponse(img);
    }
    img.build_status = 'building';
    img.build_queued = undefined;
    img.updated_at = nowISO();
    seedBuildLogs.set(img.id, '');
    pendingEvents.push(
      mkEvent({ type: 'build', time: nowISO(), image: img.name, message: `Build triggered for ${img.name}` }),
    );
    scheduleBuild(img);
    return imageResponse(img);
  },

  async imageLogs(id: string): Promise<ImageLogsDTO> {
    await delay(60);
    const img = findImageOrThrow(id);
    return clone({
      image_id: id,
      build_status: img.build_status,
      log: seedBuildLogs.get(id) ?? '',
      updated_at: img.updated_at,
    });
  },

  // --- Selection preview ----------------------------------------------------
  async selectionPreview(): Promise<SelectionPreviewDTO> {
    await delay();
    const rows: PreviewRowDTO[] = [];
    for (const n of state.nodes) {
      const template = previewTemplates[n.id];
      const pinned = n.pinned_image_id ? state.images.find((i) => i.id === n.pinned_image_id) : undefined;
      const fallbackImage = state.images.find((i) => i.is_default && i.arch === n.arch) ?? state.images.find((i) => i.is_default);
      const nextImage = template
        ? state.images.find((i) => i.id === template.next_image_id)
        : pinned ?? fallbackImage;
      const nextImageName = template ? template.next_image : pinned?.name ?? fallbackImage?.name;
      const currentImage = template ? template.current_image : n.last_booted_image_name;
      rows.push({
        node_id: n.id,
        mac: n.mac,
        hostname: n.hostname,
        node_tags: clone(template?.node_tags ?? n.tags),
        current_image: currentImage,
        next_image: nextImageName,
        next_image_id: template ? template.next_image_id : nextImage?.id,
        score: template?.score ?? 0,
        reason: template?.reason ?? (pinned ? 'Pinned' : 'Fallback default'),
        changed: template?.changed ?? currentImage !== nextImageName,
        next_image_status: nextImage?.build_status,
        next_image_queued: nextImage?.build_queued || undefined,
      });
    }
    return clone({ generated_at: nowISO(), rows });
  },

  // --- Git repos -------------------------------------------------------------
  async listGitRepos(): Promise<GitRepoListResponse> {
    await delay();
    return clone({ repos: state.repos });
  },

  async createGitRepo(req: CreateGitRepoRequest): Promise<GitRepo> {
    await delay();
    if (!req.url?.trim()) throw new Error('repository URL is required');
    const repo: GitRepo = {
      id: nextId('repo'),
      url: req.url.trim(),
      branch: req.branch?.trim() || 'main',
      poll_interval_sec: req.poll_interval_sec || 300,
      last_commit: Math.random().toString(16).slice(2, 9),
      last_synced_at: nowISO(),
      created_at: nowISO(),
    };
    state.repos.push(repo);
    return clone(repo);
  },

  async deleteGitRepo(id: string): Promise<void> {
    await delay();
    if (!state.repos.some((r) => r.id === id)) throw new Error('repository not found');
    state.repos = state.repos.filter((r) => r.id !== id);
  },

  /** POST /api/v1/git/sync — no frozen response DTO; the list envelope is the safest shape. */
  async syncGitRepos(): Promise<GitRepoListResponse> {
    await delay(400);
    for (const r of state.repos) {
      r.last_synced_at = nowISO();
      r.last_error = undefined;
    }
    pendingEvents.push(
      mkEvent({
        type: 'build',
        time: nowISO(),
        message: `Git sync complete — ${state.repos.length} repos checked; recipes registered for on-demand builds`,
      }),
    );
    return clone({ repos: state.repos });
  },

  // --- Clusters -------------------------------------------------------------

  async listClusters(): Promise<ClusterListResponse> {
    await delay(60);
    for (const c of state.clusters) refreshCluster(c);
    return clone({ clusters: state.clusters });
  },

  async createCluster(req: CreateClusterRequest): Promise<ClusterDTO> {
    await delay();
    const name = req.name.trim();
    if (!name) throw new Error('name is required');
    if (state.clusters.some((c) => c.name === name)) throw new Error(`cluster "${name}" already exists`);
    const img = findImageOrThrow(req.image_id);
    const c: ClusterDTO = {
      id: nextId('cluster'),
      name,
      status: 'provisioning',
      image_id: img.id,
      image_name: img.name,
      token_prefix: Math.random().toString(36).slice(2, 6),
      node_count: 0,
      cp_online: false,
      worker_ready: 0,
      has_kubeconfig: false,
      created_at: nowISO(),
    };
    state.clusters.push(c);
    ensureOnDemandBuild(img, `cluster ${c.name}`);
    return clone(c);
  },

  async updateCluster(id: string, patch: UpdateClusterRequest): Promise<ClusterDTO> {
    await delay();
    const c = findClusterOrThrow(id);
    if (patch.name !== undefined) {
      const name = patch.name.trim();
      if (!name) throw new Error('name is required');
      if (state.clusters.some((o) => o.id !== id && o.name === name)) {
        throw new Error(`cluster "${name}" already exists`);
      }
      c.name = name;
    }
    if (patch.image_id !== undefined && patch.image_id !== '') {
      const img = findImageOrThrow(patch.image_id);
      c.image_id = img.id;
      c.image_name = img.name;
      ensureOnDemandBuild(img, `cluster ${c.name}`);
    }
    if (patch.rotate_token) c.token_prefix = Math.random().toString(36).slice(2, 6);
    refreshCluster(c);
    return clone(c);
  },

  async deleteCluster(id: string): Promise<void> {
    await delay();
    const c = findClusterOrThrow(id);
    // Store parity: members return to unassigned and their pin is dropped
    // only when it points at this cluster's image.
    for (const n of state.nodes) {
      if (n.cluster_id !== id) continue;
      n.cluster_id = undefined;
      n.cluster_role = undefined;
      n.k8s_node = undefined;
      n.k8s_ready = undefined;
      if (c.image_id && n.pinned_image_id === c.image_id) {
        n.pinned_image_id = undefined;
        n.pinned_image_name = undefined;
      }
    }
    state.clusters = state.clusters.filter((x) => x.id !== id);
    mockKubeconfigs.delete(id);
    mockAddonRows.delete(id);
  },

  async listClusterNodes(id: string): Promise<ClusterNodesResponse> {
    await delay(60);
    findClusterOrThrow(id);
    const nodes: ClusterNodeDTO[] = [];
    for (const n of state.nodes) {
      if (n.cluster_id === id && n.cluster_role) {
        nodes.push({ mac: n.mac, role: n.cluster_role, node: clone(n), clock_warning: clockWarningFor(n) });
      }
    }
    return clone({ nodes });
  },

  async assignClusterNode(id: string, req: ClusterNodeRequest): Promise<ClusterNodeDTO> {
    await delay();
    const c = findClusterOrThrow(id);
    if (req.role !== 'control-plane' && req.role !== 'worker') {
      throw new Error(`invalid role "${req.role}"`);
    }
    const mac = req.mac.trim().toLowerCase();
    const node = state.nodes.find((n) => n.mac.toLowerCase() === mac);
    if (!node) throw new Error(`node with MAC ${req.mac} not found`);
    // Single control-plane per cluster (D4); re-assigning the current CP is
    // a no-op refresh.
    if (req.role === 'control-plane') {
      const cp = state.nodes.find((n) => n.cluster_id === id && n.cluster_role === 'control-plane');
      if (cp && cp.id !== node.id) throw new Error('cluster already has a control-plane');
    }
    node.cluster_id = id;
    node.cluster_role = req.role;
    // Per-node image override (Slice B D5): an explicit image_id pins the
    // member to it (e.g. the light Alpine k8s CP + a #nvidia GPU worker on
    // k8s-nvidia-x86_64); otherwise assignment pins the cluster image
    // (store parity) unless the cluster has no image.
    const override = req.image_id !== undefined && req.image_id !== '' ? findImageOrThrow(req.image_id) : undefined;
    if (override) {
      node.pinned_image_id = override.id;
      node.pinned_image_name = override.name;
    } else if (c.image_id) {
      node.pinned_image_id = c.image_id;
      node.pinned_image_name = c.image_name;
    }
    const assignedImage = state.images.find((i) => i.id === node.pinned_image_id);
    if (assignedImage) ensureOnDemandBuild(assignedImage, `cluster ${c.name} member ${node.mac}`);
    refreshCluster(c);
    return { mac: node.mac, role: req.role, node: clone(node), clock_warning: clockWarningFor(node) };
  },

  async unassignClusterNode(id: string, mac: string): Promise<void> {
    await delay();
    const c = findClusterOrThrow(id);
    const node = state.nodes.find(
      (n) => n.cluster_id === id && n.mac.toLowerCase() === mac.trim().toLowerCase(),
    );
    if (!node) throw new Error(`node ${mac} is not a member of cluster ${id}`);
    node.cluster_id = undefined;
    node.cluster_role = undefined;
    node.k8s_node = undefined;
    node.k8s_ready = undefined;
    refreshCluster(c);
  },

  async downloadKubeconfig(id: string): Promise<Blob> {
    await delay();
    findClusterOrThrow(id);
    const yaml = mockKubeconfigs.get(id);
    if (!yaml) throw new Error('kubeconfig has not been uploaded yet');
    return new Blob([yaml], { type: 'text/yaml' });
  },

  // --- Cluster add-ons (GPU operators, Slice B) ------------------------------

  async listClusterAddons(id: string): Promise<ClusterAddonDTO[]> {
    await delay(60);
    findClusterOrThrow(id);
    return clone(clusterAddons(id));
  },

  async updateClusterAddon(id: string, addonId: ClusterAddonID, req: UpdateClusterAddonRequest): Promise<ClusterAddonDTO> {
    await delay();
    findClusterOrThrow(id);
    const row = clusterAddons(id).find((a) => a.addon_id === addonId);
    if (!row) throw new Error(`unknown add-on "${addonId}"`);
    // Optional patch (store parity): nil fields stay unchanged; a real config
    // change re-arms the agent-reported status back to pending.
    const before = `${row.enabled}|${row.driver_mode}|${row.chart_version ?? ''}|${row.values_yaml ?? ''}`;
    if (req.enabled !== undefined) row.enabled = req.enabled;
    if (req.driver_mode !== undefined) row.driver_mode = req.driver_mode;
    if (req.chart_version !== undefined) row.chart_version = req.chart_version === '' ? undefined : req.chart_version;
    if (req.values_yaml !== undefined) row.values_yaml = req.values_yaml === '' ? undefined : req.values_yaml;
    const after = `${row.enabled}|${row.driver_mode}|${row.chart_version ?? ''}|${row.values_yaml ?? ''}`;
    if (before !== after) {
      row.status = row.enabled ? 'pending' : 'disabled';
      row.status_message = undefined;
      if (!row.enabled) row.gpu_capacity = 0;
      row.updated_at = nowISO();
    }
    return clone(row);
  },

  // --- PXE health -------------------------------------------------------------
  async pxeHealth(): Promise<PXEHealth> {
    await delay(60);
    return clone(state.health);
  },

  // --- Settings -------------------------------------------------------------
  async getSettings(): Promise<SettingsDTO> {
    await delay(60);
    return clone(state.settings);
  },

  async updateSettings(req: UpdateSettingsRequest): Promise<SettingsDTO> {
    await delay();
    if (req.ssh_pubkey !== undefined) state.settings.ssh_pubkey = req.ssh_pubkey;
    return clone(state.settings);
  },

  // --- Time management (§9.8) ------------------------------------------------
  async getTime(): Promise<TimeDTO> {
    await delay(60);
    const settings = clone(state.time);
    // Fake-but-plausible upstream probe rows: the mock never touches the
    // network, so every configured server reports synced.
    const upstream: UpstreamNTPDTO[] = settings.ntp_servers.map((server) => ({
      server,
      synced: true,
      stratum: 3,
      offset_ms: 4,
      rtt_ms: 12,
      last_check: nowISO(),
    }));
    return clone({
      server_time: nowISO(),
      relay: settings.ntp_servers.length === 0,
      upstream,
      settings,
      nodes: state.nodes.map(mkClockRow),
    });
  },

  async updateTime(req: UpdateTimeSettingsRequest): Promise<TimeSettingsDTO> {
    await delay();
    if (req.ntp_servers !== undefined) state.time.ntp_servers = [...req.ntp_servers];
    if (req.default_tz !== undefined) state.time.default_tz = req.default_tz;
    if (req.rtc_sync !== undefined) state.time.rtc_sync = req.rtc_sync;
    return clone(state.time);
  },

  // --- Server logs -------------------------------------------------------------

  /**
   * GET /api/v1/logs — mirrors internal/logring After() semantics exactly:
   * after=0 → newest limit lines; after>0 → lines with Seq > after oldest-
   * first, capped at the oldest limit (gapless poll continuation); limit<=0 →
   * empty window. next_seq is the cursor for the next poll (unchanged when
   * the window is empty).
   */
  async listLogs(after: number, limit: number): Promise<LogsResponse> {
    await delay(60);
    startLogFeed();
    if (limit <= 0) return clone({ lines: [], next_seq: after, evicted: logEvicted });
    let window: LogLine[];
    if (after === 0) {
      window = logRing.slice(Math.max(0, logRing.length - limit));
    } else {
      window = logRing.filter((l) => l.seq > after);
      if (window.length > limit) window = window.slice(0, limit);
    }
    const nextSeq = window.length > 0 ? window[window.length - 1].seq : after;
    return clone({ lines: window, next_seq: nextSeq, evicted: logEvicted });
  },

  // --- NVIDIA UEFI Unlocker ---------------------------------------------------
  async getUnlockerStatus(): Promise<UnlockerStatusDTO> {
    await delay(60);
    return clone(state.unlocker);
  },

  async updateUnlockerConfig(req: UpdateUnlockerConfigRequest): Promise<UnlockerStatusDTO> {
    await delay();
    const cfg = state.unlocker.config;
    if (req.mode !== undefined) cfg.mode = req.mode;
    if (req.countdown_sec !== undefined) cfg.countdown_sec = req.countdown_sec;
    if (req.reconnect !== undefined) cfg.reconnect = req.reconnect;
    if (req.quadro !== undefined) cfg.quadro = req.quadro;
    if (req.fail_policy !== undefined) cfg.fail_policy = req.fail_policy;
    if (req.tu10x_payload !== undefined) cfg.tu10x_payload = req.tu10x_payload;
    if (req.extra_tx_ini !== undefined) cfg.extra_tx_ini = req.extra_tx_ini;
    return clone(state.unlocker);
  },

  async prepareUnlockerAssets(req?: UnlockerPrepareRequest): Promise<UnlockerStatusDTO> {
    await delay();
    const requested = req?.families && req.families.length > 0 ? req.families : ['all'];
    const wantAll = requested.includes('all');
    for (const f of state.unlocker.families) {
      if (wantAll || requested.includes(f.family)) {
        f.ready = true;
        f.missing_files = undefined;
        if (f.total_bytes === 0) f.total_bytes = 3_670_016;
      }
    }
    state.unlocker.preparing = false;
    state.unlocker.last_error = undefined;
    return clone(state.unlocker);
  },
};
