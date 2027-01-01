import { expect, test, type Page } from '@playwright/test';
import { createServer } from 'node:http';
import { readFile } from 'node:fs/promises';

interface CompanionRequest {
  path: string;
  body: unknown;
}

/** Start a real loopback companion so the FastFarm action proxy is exercised. */
async function startCompanion() {
  const requests: CompanionRequest[] = [];
  const server = createServer((req, res) => {
    let raw = '';
    req.setEncoding('utf8');
    req.on('data', (chunk) => {
      raw += chunk;
    });
    req.on('end', () => {
      let body: unknown = {};
      try {
        body = raw ? JSON.parse(raw) : {};
      } catch {
        res.writeHead(400, { 'Content-Type': 'application/json' });
        res.end(JSON.stringify({ detail: 'invalid companion request JSON' }));
        return;
      }
      requests.push({ path: req.url ?? '', body });
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(JSON.stringify({ status: 'ok', detail: `${req.method} ${req.url} handled` }));
    });
  });
  await new Promise<void>((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      server.off('error', reject);
      resolve();
    });
  });
  const address = server.address();
  if (!address || typeof address === 'string') throw new Error('companion did not bind a TCP port');
  return {
    url: `http://127.0.0.1:${address.port}`,
    requests,
    async close() {
      await new Promise<void>((resolve) => {
        server.close(() => resolve());
        server.closeAllConnections();
      });
    },
  };
}

/**
 * Attach console/pageerror/HTTP-5xx collectors to every test page so any
 * runtime React crash or broken API binding fails loudly.
 */
function trackErrors(page: Page) {
  const pageErrors: string[] = [];
  const consoleErrors: string[] = [];
  const serverErrors: string[] = [];

  page.on('pageerror', (err) => pageErrors.push(err.message));
  page.on('console', (msg) => {
    if (msg.type() === 'error') {
      consoleErrors.push(msg.text());
    }
  });
  page.on('response', (res) => {
    if (res.status() >= 500) {
      serverErrors.push(`${res.status()} ${res.url()}`);
    }
  });

  return {
    assertClean() {
      expect(pageErrors, 'uncaught page errors').toEqual([]);
      expect(consoleErrors, 'console.error messages').toEqual([]);
      expect(serverErrors, 'HTTP 5xx responses').toEqual([]);
    },
  };
}

test.describe('FastFarm Web UI smoke suite', () => {
  test('all 7 top-level routes render cleanly with live SSE', async ({ page, request }) => {
    const errs = trackErrors(page);

    await page.goto('/');
    await expect(page.getByText('FastFarm', { exact: true }).first()).toBeVisible();
    await expect(page.getByText('SSE: Live')).toBeVisible();

    const routes: Array<{ label: string; path: string; heading: string }> = [
      { label: 'Images', path: '/images', heading: 'Images' },
      { label: 'Inventory', path: '/inventory', heading: 'Node Inventory' },
      { label: 'PXE Boot', path: '/pxe', heading: 'PXE Boot Server' },
      { label: 'Clustering', path: '/clustering', heading: 'Clustering' },
      { label: 'Logs', path: '/logs', heading: 'Server Logs' },
      { label: 'Time', path: '/time', heading: 'Time' },
      { label: 'Dashboard', path: '/', heading: 'Waiting for your first PXE boot' },
    ];

    for (const r of routes) {
      await page.getByRole('link', { name: r.label, exact: true }).click();
      await expect(page).toHaveURL(new RegExp(`${r.path === '/' ? '/$' : r.path}`));
      await expect(page.getByRole('heading', { name: r.heading }).first()).toBeVisible();
    }

    const health = (await (await request.get('/api/v1/pxe/health')).json()) as {
      option_66?: string;
      ip_address?: string;
    };
    const expectedOpt66 = health.option_66 || health.ip_address;
    if (expectedOpt66) {
      await expect(page.getByText(`set DHCP option 66 to ${expectedOpt66}`)).toBeVisible();
    }

    errs.assertClean();
  });

  test('Logs source chips ignore Go timestamps and compose with substring filter', async ({ page }) => {
    const errs = trackErrors(page);
    const lines = [
      { seq: 1, time: '2026-12-28T10:00:00Z', text: '2026/12/28 10:00:00 boot: pxe ready' },
      { seq: 2, time: '2026-12-28T10:00:01Z', text: '2026/12/28 10:00:01 cluster: gpu operator degraded needle' },
      { seq: 3, time: '2026-12-28T10:00:02Z', text: '2026/12/28 10:00:02 cluster: routine status' },
      { seq: 4, time: '2026-12-28T10:00:03Z', text: '2026/12/28 10:00:03 build img1:   STEP 1/1: COMMIT' },
      { seq: 5, time: '2026-12-28T10:00:04Z', text: '2026/12/28 10:00:04 node[52:54:00:aa:bb:01] k3s-agent: joined' },
    ];
    await page.route('**/api/v1/logs*', async (route) => {
      await route.fulfill({
        status: 200,
        contentType: 'application/json',
        body: JSON.stringify({ lines, next_seq: lines.length, evicted: 0 }),
      });
    });

    await page.goto('/logs');
    const chips = page.locator('[aria-label="Log source filters"]');
    const bootLine = page.getByText('boot: pxe ready', { exact: false });
    const degradedLine = page.getByText('cluster: gpu operator degraded needle', { exact: false });
    const routineLine = page.getByText('cluster: routine status', { exact: false });
    await expect(bootLine).toBeVisible();
    await expect(degradedLine).toBeVisible();

    await chips.getByRole('button', { name: 'boot', exact: true }).click();
    await expect(bootLine).toBeVisible();
    await expect(degradedLine).toHaveCount(0);

    await chips.getByRole('button', { name: 'cluster', exact: true }).click();
    await expect(degradedLine).toBeVisible();
    await expect(routineLine).toBeVisible();
    await expect(bootLine).toHaveCount(0);
    await page.getByLabel('Filter log lines').fill('needle');
    await expect(degradedLine).toBeVisible();
    await expect(routineLine).toHaveCount(0);
    await page.getByLabel('Filter log lines').fill('');

    await chips.getByRole('button', { name: 'build', exact: true }).click();
    await expect(page.getByText('build img1:   STEP 1/1: COMMIT', { exact: false })).toBeVisible();
    await expect(degradedLine).toHaveCount(0);
    await chips.getByRole('button', { name: 'node', exact: true }).click();
    await expect(page.getByText('node[52:54:00:aa:bb:01] k3s-agent: joined', { exact: false })).toBeVisible();

    errs.assertClean();
  });

  test('PXE page renders mixed-arch bootfiles and DHCP guidance', async ({ page }) => {
    const errs = trackErrors(page);

    await page.goto('/pxe');
    await expect(page.getByRole('heading', { name: 'PXE Boot Server' })).toBeVisible();
    await expect(page.getByText('ipxe-x86_64.efi').first()).toBeVisible();
    await expect(page.getByText('ipxe-arm64.efi').first()).toBeVisible();
    await expect(page.getByText('undionly.kpxe').first()).toBeVisible();

    errs.assertClean();
  });

  test('HealthBar saves default SSH public key and persists across reload', async ({ page }) => {
    const errs = trackErrors(page);
    const key = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFastFarmPlaywrightSmokeKey00000000000000 e2e@fastfarm';

    await page.goto('/');
    await page.getByRole('button', { name: /\+ Set Default SSH Key/ }).click();
    await page.getByPlaceholder(/ssh-ed25519/).fill(key);
    await page.getByRole('button', { name: 'Save', exact: true }).click();

    await expect(page.getByRole('button', { name: /SSH Key: Configured/ })).toBeVisible();

    await page.reload();
    await expect(page.getByRole('button', { name: /SSH Key: Configured/ })).toBeVisible();

    errs.assertClean();
  });

  test('real node checkin populates Dashboard, Inventory, Images Preview, and Time', async ({ page, request }) => {
    const errs = trackErrors(page);

    // Register a real node via the Discovery OS checkin endpoint (no mocks).
    const checkin = await request.post('/api/v1/checkin', {
      data: {
        mac: '52:54:00:aa:bb:01',
        arch: 'x86_64',
        hostname: 'gpu-smoke-01',
        system_uuid: '00000000-0000-0000-0000-525400aabb01',
        manufacturer: 'QEMU',
        product_name: 'Standard PC (Q35)',
        cpu_model: 'Test Xeon',
        cpu_cores: 8,
        cpu_threads: 16,
        memory_mib: 65536,
        pci_devices: [
          {
            vendor_id: '0x10de',
            device_id: '0x2684',
            class: '0x0300',
            summary: 'NVIDIA RTX 4090',
          },
        ],
        nics: [{ name: 'eth0', mac: '52:54:00:aa:bb:01', speed_mbps: 10000, link_up: true }],
        block_devices: [{ name: 'nvme0n1', size_bytes: 512 * 1024 * 1024 * 1024, transport: 'nvme', model: 'Test NVMe' }],
      },
    });
    expect(checkin.ok()).toBeTruthy();
    const nodeID = ((await checkin.json()) as { node_id: string }).node_id;

    try {
      // Dashboard shows the checked-in node by MAC with derived #nvidia tag.
      await page.goto('/');
      await expect(page.getByText('52:54:00:aa:bb:01').first()).toBeVisible();
      await expect(page.getByText('#nvidia').first()).toBeVisible();

      // Inventory shows the node and opens its hardware inspector.
      await page.goto('/inventory');
      await expect(page.getByText('52:54:00:aa:bb:01').first()).toBeVisible();
      await page.getByText('52:54:00:aa:bb:01').first().click();
      await expect(page.getByText('Standard PC (Q35)').first()).toBeVisible();

      // Images page shows seeded default-x86_64 and opens Preview Selection.
      await page.goto('/images');
      await expect(page.getByText('default-x86_64').first()).toBeVisible();
      await page.getByRole('button', { name: /Preview Selection/ }).click();
      await expect(page.getByText('52:54:00:aa:bb:01').first()).toBeVisible();

      // Time page lists the node under Node clocks.
      await page.goto('/time');
      await expect(page.getByRole('heading', { name: 'Node clocks' })).toBeVisible();
      await expect(page.getByText('52:54:00:aa:bb:01').first()).toBeVisible();

      errs.assertClean();
    } finally {
      if (nodeID) await request.delete(`/api/v1/nodes/${nodeID}`).catch(() => undefined);
    }
  });

  test('Time page queues, cancels, and clears skewed node remediation', async ({ page, request }) => {
    test.setTimeout(60_000);
    const errs = trackErrors(page);
    const mac = '52:54:00:aa:bb:46';
    const ip = '192.0.2.46';
    let nodeID: string | undefined;

    const ready = async (nodeTimeMS: number) => {
      const response = await request.post(`/api/v1/nodes/${mac}/ready`, {
        data: {
          ip,
          image: 'default-x86_64',
          node_time_ms: nodeTimeMS,
          clock_tz: 'UTC',
          rtc_utc: true,
        },
      });
      expect(response.ok()).toBeTruthy();
    };

    try {
      const checkin = await request.post('/api/v1/checkin', {
        data: {
          mac,
          arch: 'x86_64',
          hostname: 'time-skew-smoke-01',
          system_uuid: '00000000-0000-0000-0000-525400aabb46',
          manufacturer: 'QEMU',
          product_name: 'Standard PC (Q35)',
          cpu_model: 'Test Xeon',
          cpu_cores: 2,
          cpu_threads: 2,
          memory_mib: 2048,
          pci_devices: [],
          nics: [{ name: 'eth0', mac, speed_mbps: 1000, link_up: true }],
          block_devices: [],
        },
      });
      expect(checkin.ok()).toBeTruthy();
      nodeID = ((await checkin.json()) as { node_id: string }).node_id;
      await ready(Date.now() - 5000);

      await page.goto('/time');
      const row = page.getByRole('row').filter({ hasText: mac });
      await expect(row).toBeVisible();
      await expect(row).toContainText('skewed');
      const guidance = page.getByRole('heading', { name: 'How to resolve clock skew', exact: true });
      await expect(guidance).toBeVisible();
      const rebootButton = row.getByRole('button', { name: 'Reboot OS', exact: true });
      await expect(rebootButton).toBeEnabled();

      await rebootButton.click();
      const confirmation = page.getByRole('dialog', { name: 'Reboot OS (in-band)?', exact: true });
      await expect(confirmation).toBeVisible();
      await expect(confirmation).toContainText('soft in-band OS reboot');
      await expect(confirmation).toContainText('no SSH or IPMI/BMC used');
      const requested = page.waitForResponse(
        (response) =>
          response.url().endsWith(`/api/v1/nodes/${nodeID}/reboot`) && response.request().method() === 'POST',
      );
      await confirmation.getByRole('button', { name: 'Reboot OS', exact: true }).click();
      expect((await requested).ok()).toBeTruthy();
      await expect(confirmation).toHaveCount(0);
      await expect(row.getByText('Queued (≤30s)', { exact: true })).toBeVisible();
      await expect(row.getByRole('button', { name: 'Cancel', exact: true })).toBeVisible();

      const cancelled = page.waitForResponse(
        (response) =>
          response.url().endsWith(`/api/v1/nodes/${nodeID}/reboot`) && response.request().method() === 'DELETE',
      );
      await row.getByRole('button', { name: 'Cancel', exact: true }).click();
      expect((await cancelled).ok()).toBeTruthy();
      await expect(row.getByText('Queued (≤30s)', { exact: true })).toHaveCount(0);
      await expect(rebootButton).toBeEnabled();

      // A heartbeat within the ±2 s window clears both skew and the guidance card.
      await ready(Date.now() - 1000);
      await page.reload();
      await expect(row).toContainText('synced');
      await expect(guidance).toHaveCount(0);
      errs.assertClean();
    } finally {
      if (nodeID) await request.delete(`/api/v1/nodes/${nodeID}`).catch(() => undefined);
    }
  });

  test('Inventory queues, cancels, and delivers one-shot in-band OS reboot', async ({ page, request }) => {
    const errs = trackErrors(page);
    const mac = '52:54:00:aa:bb:45';
    const ip = '192.0.2.45';
    const checkin = await request.post('/api/v1/checkin', {
      data: {
        mac,
        arch: 'x86_64',
        hostname: 'reboot-smoke-01',
        system_uuid: '00000000-0000-0000-0000-525400aabb45',
        manufacturer: 'QEMU',
        product_name: 'Standard PC (Q35)',
        cpu_model: 'Test Xeon',
        cpu_cores: 2,
        cpu_threads: 2,
        memory_mib: 2048,
        pci_devices: [],
        nics: [{ name: 'eth0', mac, speed_mbps: 1000, link_up: true }],
        block_devices: [],
      },
    });
    expect(checkin.ok()).toBeTruthy();
    const checkinBody = (await checkin.json()) as { node_id: string; status: string };
    const nodeID = checkinBody.node_id;
    expect(checkinBody.status).not.toBe('online');

    const ready = async () => {
      const response = await request.post(`/api/v1/nodes/${mac}/ready`, {
        data: { ip, image: 'default-x86_64' },
      });
      expect(response.ok()).toBeTruthy();
      return (await response.json()) as { reboot_requested?: boolean };
    };

    try {
      await page.goto(`/inventory?node=${encodeURIComponent(nodeID)}`);
      const inspector = page.getByRole('dialog', { name: `Node inspector ${nodeID}`, exact: true });
      const rebootButton = inspector.getByRole('button', { name: 'Reboot OS', exact: true });
      await expect(inspector).toBeVisible();
      await expect(rebootButton).toBeDisabled();
      await expect(rebootButton).toHaveAttribute(
        'title',
        'In-band OS reboot requires an Online node; use a BMC/IPMI plugin or physical power cycle for offline/hung nodes.',
      );

      const initialReady = await ready();
      expect(initialReady.reboot_requested).toBeUndefined();
      await page.reload();
      await expect(inspector).toBeVisible();
      await expect(rebootButton).toBeEnabled();

      const queueReboot = async () => {
        await rebootButton.click();
        const confirmation = page.getByRole('dialog', { name: 'Reboot OS (in-band)?', exact: true });
        await expect(confirmation).toBeVisible();
        await expect(confirmation).toContainText('soft in-band OS reboot');
        await expect(confirmation).toContainText('no SSH or IPMI/BMC used');
        const requested = page.waitForResponse(
          (response) =>
            response.url().endsWith(`/api/v1/nodes/${nodeID}/reboot`) && response.request().method() === 'POST',
        );
        await confirmation.getByRole('button', { name: 'Reboot OS', exact: true }).click();
        expect((await requested).ok()).toBeTruthy();
        await expect(confirmation).toHaveCount(0);
        await expect(inspector.getByText('OS reboot queued (≤30s)', { exact: true })).toBeVisible();
        await expect(inspector.getByRole('button', { name: 'Cancel', exact: true })).toBeVisible();
      };

      await queueReboot();
      const cancelled = page.waitForResponse(
        (response) =>
          response.url().endsWith(`/api/v1/nodes/${nodeID}/reboot`) && response.request().method() === 'DELETE',
      );
      await inspector.getByRole('button', { name: 'Cancel', exact: true }).click();
      expect((await cancelled).ok()).toBeTruthy();
      await expect(inspector.getByText('OS reboot queued (≤30s)', { exact: true })).toHaveCount(0);
      await expect(rebootButton).toBeEnabled();

      await queueReboot();
      const delivered = await ready();
      expect(delivered.reboot_requested).toBe(true);
      await page.reload();
      await expect(inspector).toBeVisible();
      await expect(inspector.getByText('OS reboot queued (≤30s)', { exact: true })).toHaveCount(0);
      await expect(rebootButton).toBeEnabled();

      const followUp = await ready();
      expect(followUp.reboot_requested).toBeUndefined();
      errs.assertClean();
    } finally {
      await request.delete(`/api/v1/nodes/${nodeID}`).catch(() => undefined);
    }
  });

  test('pending image is labeled for on-demand pinning and shown in Selection Preview', async ({ page, request }) => {
    const errs = trackErrors(page);
    const mac = '52:54:00:aa:bb:43';
    const imageName = 'smoke-pending-on-demand';
    let nodeID: string | undefined;
    let imageID: string | undefined;

    try {
      // Register first: creating the pending recipe afterward avoids triggering
      // demand during check-in and keeps the UI assertion deterministic.
      const checkin = await request.post('/api/v1/checkin', {
        data: {
          mac,
          arch: 'x86_64',
          hostname: 'pending-smoke-01',
          system_uuid: '00000000-0000-0000-0000-525400aabb43',
          manufacturer: 'QEMU',
          product_name: 'Standard PC (Q35)',
          cpu_model: 'Test Xeon',
          cpu_cores: 2,
          cpu_threads: 2,
          memory_mib: 2048,
          pci_devices: [],
          nics: [{ name: 'eth0', mac, speed_mbps: 1000, link_up: true }],
          block_devices: [],
        },
      });
      expect(checkin.ok()).toBeTruthy();
      nodeID = (await checkin.json()).node_id as string;

      const created = await request.post('/api/v1/images', {
        data: {
          name: imageName,
          arch: 'x86_64',
          oci_ref: 'ghcr.io/example/smoke-pending:latest',
          tags: [{ tag: '#x86_64', required: false }],
          priority: 1000,
          enabled: true,
        },
      });
      expect(created.ok()).toBeTruthy();
      const image = (await created.json()) as { id: string; build_status: string };
      imageID = image.id;
      expect(image.build_status).toBe('pending');

      await page.goto(`/inventory?node=${encodeURIComponent(nodeID)}`);
      const inspector = page.getByRole('dialog', { name: `Node inspector ${nodeID}`, exact: true });
      await expect(inspector).toBeVisible();
      const pin = inspector.getByLabel('Pin Image', { exact: true });
      const pendingOption = pin.locator('option').filter({ hasText: imageName });
      await expect(pendingOption).toHaveCount(1);
      await expect(pendingOption).toContainText('(not built — builds on demand)');

      await page.goto('/images');
      await page.getByRole('button', { name: /Preview Selection/ }).click();
      const previewRow = page.getByRole('row').filter({ hasText: mac });
      await expect(previewRow).toContainText(imageName);
      await expect(previewRow.getByText('pending — builds on demand', { exact: true })).toBeVisible();

      errs.assertClean();
    } finally {
      if (imageID) await request.delete(`/api/v1/images/${imageID}`).catch(() => undefined);
      if (nodeID) await request.delete(`/api/v1/nodes/${nodeID}`).catch(() => undefined);
    }
  });

  test('Inventory YAML import previews, applies, and exports without passwords', async ({ page, request }) => {
    const errs = trackErrors(page);
    const mac = '52:54:00:aa:bb:44';
    const hostname = 'yaml-smoke-01';
    const imageName = 'smoke-future-image';
    const password = 'yaml-smoke-plaintext-canary';
    const document = `version: 1
nodes:
  - mac: "${mac}"
    hostname: "${hostname}"
    manual_tags: ["#Rack-Smoke"]
    pinned_image: "${imageName}"
    bmc:
      ip: "192.0.2.44"
      user: "smoke-admin"
      password: "${password}"
`;

    try {
      await page.goto('/inventory');
      await page.getByRole('button', { name: 'Import YAML', exact: true }).click();
      const importDialog = page.getByRole('dialog', { name: 'Import Inventory YAML', exact: true });
      await importDialog.getByLabel('Inventory YAML', { exact: true }).fill(document);
      await importDialog.getByRole('button', { name: 'Preview Import', exact: true }).click();
      await expect(importDialog).toContainText('does not exist yet');
      await expect(importDialog).toContainText('Created');
      await expect(importDialog).toContainText(hostname);
      await expect(importDialog.getByRole('button', { name: 'Apply Import', exact: true })).toBeEnabled();

      const applied = page.waitForResponse(
        (response) => response.url().includes('/api/v1/inventory/import') && response.request().method() === 'POST',
      );
      await importDialog.getByRole('button', { name: 'Apply Import', exact: true }).click();
      expect((await applied).ok()).toBeTruthy();
      await expect(importDialog).toHaveCount(0);
      const row = page.getByRole('row').filter({ hasText: mac });
      await expect(row).toBeVisible();
      await expect(row).toContainText(hostname);
      await expect(row).toContainText(`pending: ${imageName}`);
      await expect(row.getByTitle('Pre-seeded — awaits first Discovery PXE boot').first()).toBeVisible();

      await page.getByRole('button', { name: 'Export YAML', exact: true }).click();
      const exportDialog = page.getByRole('dialog', { name: 'Export Inventory YAML', exact: true });
      const passwordCheckbox = exportDialog.getByRole('checkbox', { name: /Include BMC passwords/ });
      await expect(passwordCheckbox).not.toBeChecked();
      const downloaded = page.waitForEvent('download');
      await exportDialog.getByRole('button', { name: 'Download fastfarm-nodes.yaml', exact: true }).click();
      const download = await downloaded;
      expect(download.suggestedFilename()).toBe('fastfarm-nodes.yaml');
      const path = await download.path();
      expect(path).toBeTruthy();
      const yaml = await readFile(path!, 'utf8');
      expect(yaml).toContain(mac);
      expect(yaml).toContain(hostname);
      expect(yaml).toContain('#rack-smoke');
      expect(yaml).toMatch(new RegExp(`pinned_image:\\s*["']?${imageName}`));
      expect(yaml).not.toContain(password);
      expect(yaml).not.toMatch(/password:/);

      errs.assertClean();
    } finally {
      const response = await request.get('/api/v1/nodes').catch(() => null);
      if (response?.ok()) {
        const payload = (await response.json()) as { nodes: Array<{ id: string; mac: string }> };
        const node = payload.nodes.find((candidate) => candidate.mac === mac);
        if (node) await request.delete(`/api/v1/nodes/${node.id}`).catch(() => undefined);
      }
    }
  });

  test('Clustering page creates cluster, toggles GPU operator, and deletes cleanly', async ({ page }) => {
    const errs = trackErrors(page);

    await page.goto('/clustering');
    await expect(page.getByRole('heading', { name: 'Clustering' })).toBeVisible();

    await page.getByLabel('Cluster name').fill('smoke-k8s');
    const select = page.getByLabel('Image');
    // Pending/building recipes are selectable too; keep this existing test on
    // a ready image so it does not depend on picker ordering or start a build.
    const readyOptionVal = await select.locator('option').evaluateAll((options) => {
      const option = options.find(
        (candidate) =>
          candidate.value && !/not built|building…|rebuild queued|build queued/.test(candidate.textContent ?? ''),
      );
      return option?.getAttribute('value');
    });
    expect(readyOptionVal).toBeTruthy();
    await select.selectOption(readyOptionVal!);

    const createdCluster = page.waitForResponse(
      (response) => response.url().endsWith('/api/v1/clusters') && response.request().method() === 'POST',
    );
    await page.getByRole('button', { name: /Create cluster/ }).click();
    expect((await createdCluster).ok()).toBeTruthy();

    // Creation selects the detail ID but the list is refreshed by the next
    // poll. Reload once so the test waits for the actual cluster card rather
    // than matching the creation toast.
    await page.reload();
    const clusterCard = page.getByRole('button', { name: /smoke-k8s/ });
    await expect(clusterCard).toBeVisible();
    await clusterCard.click();

    // GPU operators section renders NVIDIA CUDA + AMD ROCm cards; enable & disable NVIDIA.
    await expect(page.getByRole('heading', { name: 'GPU operators' })).toBeVisible();
    await expect(page.getByText('NVIDIA GPU Operator (CUDA)')).toBeVisible();
    await expect(page.getByText('AMD GPU Operator (ROCm)')).toBeVisible();

    const nvCard = page.locator('div', { hasText: 'NVIDIA GPU Operator (CUDA)' }).filter({ has: page.getByRole('button', { name: /^(Enable|Disable)$/ }) }).last();
    await nvCard.getByRole('button', { name: 'Enable', exact: true }).click();
    await expect(nvCard.getByRole('button', { name: 'Disable', exact: true })).toBeVisible();
    await nvCard.getByRole('button', { name: 'Disable', exact: true }).click();
    await expect(nvCard.getByRole('button', { name: 'Enable', exact: true })).toBeVisible();

    // Delete cluster via window.confirm dialog.
    page.once('dialog', (d) => d.accept());
    await page.getByRole('button', { name: /Delete/ }).click();
    await expect(page.getByText('Cluster "smoke-k8s" deleted')).toBeVisible();

    errs.assertClean();
  });

  test('Clustering readiness follows live k8s heartbeats and kubeconfig', async ({ page, request }) => {
    test.setTimeout(60_000);
    const errs = trackErrors(page);
    const clusterName = 'smoke-honest-readiness';
    const cpMac = '52:54:00:aa:bb:61';
    const workerMac = '52:54:00:aa:bb:62';
    const cpIP = '192.0.2.61';
    const workerIP = '192.0.2.62';
    const nodeIDs: string[] = [];
    let clusterID: string | undefined;

    const register = async (mac: string, hostname: string) => {
      const response = await request.post('/api/v1/checkin', {
        data: {
          mac,
          arch: 'x86_64',
          hostname,
          system_uuid: `00000000-0000-0000-0000-525400aabb${mac.slice(-2)}`,
          manufacturer: 'QEMU',
          product_name: 'Standard PC (Q35)',
          cpu_model: 'Test Xeon',
          cpu_cores: 2,
          cpu_threads: 2,
          memory_mib: 2048,
          pci_devices: [],
          nics: [{ name: 'eth0', mac, speed_mbps: 1000, link_up: true }],
          block_devices: [],
        },
      });
      expect(response.ok()).toBeTruthy();
      const body = (await response.json()) as { node_id: string; status: string };
      nodeIDs.push(body.node_id);
      if (body.status !== 'booting' && body.status !== 'online') {
        const booting = await request.patch(`/api/v1/nodes/${body.node_id}`, {
          data: { status: 'booting' },
        });
        expect(booting.ok()).toBeTruthy();
      }
      return body.node_id;
    };

    const ready = async (mac: string, ip: string, k8s?: { k8s_node: string; k8s_ready: boolean }) => {
      const response = await request.post(`/api/v1/nodes/${mac}/ready`, {
        data: { ip, image: '', ...(k8s ?? {}) },
      });
      expect(response.ok()).toBeTruthy();
    };

    const selectCluster = async () => {
      const card = page.getByRole('button', { name: new RegExp(clusterName) });
      await expect(card).toBeVisible();
      await card.click();
    };
    const reloadCluster = async () => {
      await page.reload();
      await selectCluster();
    };
    const controlPlaneCard = () => page.getByText('Control-plane', { exact: true }).locator('..');
    const workersCard = () => page.getByText('Workers joined', { exact: true }).locator('..');
    const download = () => page.getByRole('button', { name: 'Download kubeconfig', exact: true });

    try {
      await register(cpMac, 'honest-cp');
      await register(workerMac, 'honest-worker');
      const created = await request.post('/api/v1/clusters', { data: { name: clusterName } });
      expect(created.status()).toBe(201);
      const cluster = (await created.json()) as { id: string };
      clusterID = cluster.id;
      const id = cluster.id;

      for (const [mac, role] of [
        [cpMac, 'control-plane'],
        [workerMac, 'worker'],
      ] as const) {
        const assigned = await request.post(`/api/v1/clusters/${id}/nodes`, { data: { mac, role } });
        expect(assigned.ok()).toBeTruthy();
      }

      // OS heartbeats alone must not make the cluster ready.
      await ready(cpMac, cpIP);
      await ready(workerMac, workerIP);
      await page.goto('/clustering');
      await selectCluster();
      await expect(page.getByText('provisioning', { exact: true }).first()).toBeVisible();
      await expect(controlPlaneCard()).toContainText('waiting for k3s');
      await expect(workersCard()).toContainText('0 / 1');
      await expect(download()).toBeDisabled();
      const cpRow = page.getByRole('row').filter({ hasText: cpMac });
      const workerRow = page.getByRole('row').filter({ hasText: workerMac });
      await expect(cpRow).toContainText('waiting for k3s');
      await expect(workerRow).toContainText('waiting for k3s');

      // The CP becomes k8s-ready and uploads kubeconfig: workers are still joining.
      await ready(cpMac, cpIP, { k8s_node: 'smoke-cp', k8s_ready: true });
      const uploaded = await request.post(`/api/v1/clusters/${id}/kubeconfig?mac=${cpMac}`, {
        headers: { 'Content-Type': 'application/yaml' },
        data: 'apiVersion: v1\nclusters:\n- cluster:\n    server: https://127.0.0.1:6443\n',
      });
      expect(uploaded.status()).toBe(204);
      await reloadCluster();
      await expect(page.getByText('forming', { exact: true }).first()).toBeVisible();
      await expect(controlPlaneCard()).toContainText('k3s ready');
      await expect(workersCard()).toContainText('0 / 1');
      await expect(download()).toBeEnabled();
      await expect(cpRow).toContainText('smoke-cp');
      await expect(cpRow).toContainText('ready');

      // The worker live probe completes the cluster.
      await ready(workerMac, workerIP, { k8s_node: 'smoke-worker', k8s_ready: true });
      await reloadCluster();
      await expect(page.getByText('ready', { exact: true }).first()).toBeVisible();
      await expect(workersCard()).toContainText('1 / 1');
      await expect(workerRow).toContainText('smoke-worker');
      await expect(workerRow).toContainText('ready');

      errs.assertClean();
    } finally {
      if (clusterID) await request.delete(`/api/v1/clusters/${clusterID}`).catch(() => undefined);
      for (const nodeID of nodeIDs) {
        await request.delete(`/api/v1/nodes/${nodeID}`).catch(() => undefined);
      }
    }
  });

  test('Inventory BMC and companion plugin actions preserve zero-plugin state', async ({ page, request }) => {
    const errs = trackErrors(page);
    const mac = '52:54:00:aa:bb:42';
    const password = 'smoke-bmc-secret-do-not-return';
    const pluginName = 'smoke-farmhand';
    const temporaryPluginName = 'smoke-notify';
    const checkin = await request.post('/api/v1/checkin', {
      data: {
        mac,
        arch: 'x86_64',
        hostname: 'plugin-smoke-01',
        system_uuid: '00000000-0000-0000-0000-525400aabb42',
        manufacturer: 'QEMU',
        product_name: 'Standard PC (Q35)',
        cpu_model: 'Test Xeon',
        cpu_cores: 2,
        cpu_threads: 2,
        memory_mib: 2048,
        pci_devices: [],
        nics: [{ name: 'eth0', mac, speed_mbps: 1000, link_up: true }],
        block_devices: [],
      },
    });
    expect(checkin.ok()).toBeTruthy();
    const nodeID = (await checkin.json()).node_id as string;
    const companion = await startCompanion();

    try {
      // A fresh registry must produce no plugin card, badges, or action DOM.
      const initialPlugins = page.waitForResponse(
        (response) => response.url().endsWith('/api/v1/plugins') && response.request().method() === 'GET',
      );
      await page.goto('/inventory');
      await initialPlugins;
      await expect(page.locator('section[aria-label="Plugins"]')).toHaveCount(0);
      await expect(page.locator('[data-plugin-name]')).toHaveCount(0);
      await expect(page.getByText('Plugin Actions', { exact: true })).toHaveCount(0);
      await expect(page.locator('section[aria-label="Out-of-Band / BMC"]')).toHaveCount(0);

      const inspectorPlugins = page.waitForResponse(
        (response) => response.url().endsWith('/api/v1/plugins') && response.request().method() === 'GET',
      );
      await page.goto(`/inventory?node=${encodeURIComponent(nodeID)}`);
      await inspectorPlugins;
      const inspector = page.getByRole('dialog', { name: `Node inspector ${nodeID}`, exact: true });
      await expect(inspector).toBeVisible();
      await expect(inspector.getByText('Standard PC (Q35)')).toBeVisible();
      const bmc = inspector.locator('section[aria-label="Out-of-Band / BMC"]');
      await expect(page.locator('section[aria-label="Plugins"]')).toHaveCount(0);
      await expect(page.locator('[data-plugin-name]')).toHaveCount(0);
      await expect(inspector.getByText('Plugin Actions', { exact: true })).toHaveCount(0);
      await expect(bmc).toHaveCount(0);

      // A non-BMC plugin must not expose the BMC form on a fresh node.
      const temporaryManifest = {
        name: temporaryPluginName,
        version: '1.0.0',
        callback_url: companion.url,
        needs_bmc_creds: false,
        capabilities: [],
        hooks: [],
      };
      const temporaryRegistered = await request.post('/api/v1/plugins/register', {
        data: temporaryManifest,
      });
      expect(temporaryRegistered.ok()).toBeTruthy();
      const temporaryPlugins = page.waitForResponse(async (response) => {
        if (!response.url().endsWith('/api/v1/plugins') || response.request().method() !== 'GET') return false;
        const payload = (await response.json()) as { plugins?: Array<{ name: string }> };
        return payload.plugins?.some((plugin) => plugin.name === temporaryPluginName) ?? false;
      });
      await page.reload();
      await temporaryPlugins;
      await expect(page.locator('section[aria-label="Plugins"]')).toBeVisible();
      await expect(page.locator(`[data-plugin-name="${temporaryPluginName}"]`).first()).toBeVisible();
      await expect(inspector.getByText('Standard PC (Q35)')).toBeVisible();
      await expect(bmc).toHaveCount(0);
      const temporaryDeleted = await request.delete(`/api/v1/plugins/${temporaryPluginName}`);
      expect(temporaryDeleted.ok()).toBeTruthy();

      // Registering a BMC-capable plugin exposes the editor even before any
      // BMC data has been stored on the node.
      const manifest = {
        name: pluginName,
        version: '1.0.0',
        callback_url: companion.url,
        needs_bmc_creds: true,
        capabilities: [
          { id: 'node.ping', label: 'Ping Node', scope: 'node' },
          {
            id: 'node.configure',
            label: 'Configure Node',
            scope: 'node',
            params: [
              { name: 'hostname', label: 'Hostname', type: 'string', required: true, default: 'plugin-smoke-01' },
              { name: 'image_url', label: 'Image URL', type: 'url', placeholder: 'https://example.test/image.iso' },
              { name: 'retries', label: 'Retries', type: 'number', default: 2 },
              { name: 'force', label: 'Force', type: 'boolean', default: false },
              {
                name: 'mode',
                label: 'Mode',
                type: 'select',
                required: true,
                default: 'safe',
                options: ['safe', 'fast'],
              },
            ],
          },
          { id: 'cluster.refresh', label: 'Refresh Cluster', scope: 'global' },
        ],
        hooks: [],
      };
      const registered = await request.post('/api/v1/plugins/register', { data: manifest });
      expect(registered.ok()).toBeTruthy();
      const registeredPlugins = page.waitForResponse(async (response) => {
        if (!response.url().endsWith('/api/v1/plugins') || response.request().method() !== 'GET') return false;
        const payload = (await response.json()) as { plugins?: Array<{ name: string }> };
        return payload.plugins?.some((plugin) => plugin.name === pluginName) ?? false;
      });
      await page.reload();
      await registeredPlugins;

      const card = page.locator('section[aria-label="Plugins"]');
      await expect(card).toBeVisible();
      await expect(card.locator(`[data-plugin-name="${pluginName}"]`).first()).toBeVisible();
      const currentInspector = page.getByRole('dialog', { name: `Node inspector ${nodeID}`, exact: true });
      await expect(currentInspector).toBeVisible();
      await expect(bmc).toBeVisible();

      await bmc.getByLabel('BMC IP', { exact: true }).fill('192.0.2.42');
      await bmc.getByLabel('BMC Username', { exact: true }).fill('smoke-admin');
      await bmc.getByLabel('BMC Password', { exact: true }).fill(password);
      await bmc.getByRole('button', { name: 'Save', exact: true }).click();
      await expect(bmc.getByText('Password configured', { exact: true })).toBeVisible();
      await expect(bmc.getByLabel('BMC Password', { exact: true })).toHaveValue('');

      const nodesResponse = await request.get('/api/v1/nodes');
      expect(nodesResponse.ok()).toBeTruthy();
      const nodesPayload = (await nodesResponse.json()) as {
        nodes: Array<Record<string, unknown>>;
      };
      const savedNode = nodesPayload.nodes.find((node) => node.id === nodeID);
      expect(savedNode).toBeDefined();
      expect(savedNode?.bmc_ip).toBe('192.0.2.42');
      expect(savedNode?.bmc_user).toBe('smoke-admin');
      expect(savedNode?.has_bmc_password).toBe(true);
      expect(JSON.stringify(nodesPayload)).not.toContain(password);
      expect(JSON.stringify(nodesPayload)).not.toContain('"bmc_password"');

      const ping = currentInspector.getByRole('button', { name: 'Ping Node', exact: true });
      const configure = currentInspector.getByRole('button', { name: 'Configure Node', exact: true });
      await expect(ping).toBeVisible();
      await expect(configure).toBeVisible();

      // Zero-parameter actions execute immediately and surface plugin detail.
      await ping.click();
      await expect(page.getByRole('status').filter({ hasText: 'POST /actions/node.ping handled' })).toBeVisible();

      // Parameterized actions render every declared input type and submit typed values.
      await configure.click();
      const paramDialog = page.getByRole('dialog', { name: 'Configure Node', exact: true });
      await expect(paramDialog).toBeVisible();
      await expect(paramDialog.getByLabel('Hostname', { exact: true })).toBeVisible();
      await expect(paramDialog.getByLabel('Image URL', { exact: true })).toBeVisible();
      await expect(paramDialog.getByLabel('Retries', { exact: true })).toBeVisible();
      await expect(paramDialog.getByLabel('Force', { exact: true })).toBeVisible();
      await expect(paramDialog.getByLabel('Mode', { exact: true })).toBeVisible();
      await paramDialog.getByLabel('Hostname', { exact: true }).fill('configured-node');
      await paramDialog.getByLabel('Image URL', { exact: true }).fill('https://example.test/ubuntu.iso');
      await paramDialog.getByLabel('Retries', { exact: true }).fill('3');
      await paramDialog.getByLabel('Force', { exact: true }).check();
      await paramDialog.getByLabel('Mode', { exact: true }).selectOption('fast');
      await paramDialog.getByRole('button', { name: 'Run', exact: true }).click();
      await expect(paramDialog).toHaveCount(0);
      await expect(page.getByRole('status').filter({ hasText: 'POST /actions/node.configure handled' })).toBeVisible();

      // The inspector is a modal overlay, so close it before using the
      // global-actions card behind it.
      await currentInspector.getByRole('button', { name: 'Close inspector', exact: true }).click();
      await expect(currentInspector).toHaveCount(0);

      // Global capabilities use the same proxy without a node context.
      await card.getByRole('button', { name: 'Refresh Cluster', exact: true }).click();
      await expect(page.getByRole('status').filter({ hasText: 'POST /actions/cluster.refresh handled' })).toBeVisible();

      expect(companion.requests.map((item) => item.path)).toEqual([
        '/actions/node.ping',
        '/actions/node.configure',
        '/actions/cluster.refresh',
      ]);
      const configureRequest = companion.requests.find((item) => item.path === '/actions/node.configure');
      expect(configureRequest?.body).toMatchObject({
        node_id: nodeID,
        extra: {
          hostname: 'configured-node',
          image_url: 'https://example.test/ubuntu.iso',
          retries: 3,
          force: true,
          mode: 'fast',
        },
      });
      const globalRequest = companion.requests.find((item) => item.path === '/actions/cluster.refresh');
      expect(globalRequest?.body).toMatchObject({ extra: {} });
      expect(globalRequest?.body).not.toHaveProperty('node_id');

      // Removing the plugin restores zero plugin UI while stored BMC data
      // keeps the BMC editor available for review and cleanup.
      await card.getByRole('button', { name: 'Remove', exact: true }).click();
      const removeDialog = page.getByRole('dialog', { name: `Remove plugin ${pluginName}?`, exact: true });
      await removeDialog.getByRole('button', { name: 'Remove', exact: true }).click();
      await expect(page.locator('section[aria-label="Plugins"]')).toHaveCount(0);
      await expect(page.locator('[data-plugin-name]')).toHaveCount(0);

      await page.goto(`/inventory?node=${encodeURIComponent(nodeID)}`);
      const finalInspector = page.getByRole('dialog', { name: `Node inspector ${nodeID}`, exact: true });
      await expect(finalInspector).toBeVisible();
      await expect(page.locator('section[aria-label="Plugins"]')).toHaveCount(0);
      await expect(page.locator('[data-plugin-name]')).toHaveCount(0);
      await expect(finalInspector.getByText('Plugin Actions', { exact: true })).toHaveCount(0);
      const retainedBmc = finalInspector.locator('section[aria-label="Out-of-Band / BMC"]');
      await expect(retainedBmc).toBeVisible();
      await expect(retainedBmc).toContainText(
        'No BMC plugin is currently registered; existing BMC settings remain editable so you can review or clear them.',
      );

      await retainedBmc.getByRole('button', { name: 'Clear', exact: true }).click();
      await expect(retainedBmc.getByText('Password configured', { exact: true })).toHaveCount(0);
      await retainedBmc.getByLabel('BMC IP', { exact: true }).fill('');
      await retainedBmc.getByLabel('BMC Username', { exact: true }).fill('');
      await retainedBmc.getByRole('button', { name: 'Save', exact: true }).click();
      await expect(retainedBmc).toHaveCount(0);

      const remaining = await request.get('/api/v1/plugins');
      expect(await remaining.json()).toEqual({ plugins: [] });

      errs.assertClean();
    } finally {
      await companion.close();
      await request.delete(`/api/v1/plugins/${pluginName}`).catch(() => undefined);
      await request.delete(`/api/v1/plugins/${temporaryPluginName}`).catch(() => undefined);
      await request.delete(`/api/v1/nodes/${nodeID}`).catch(() => undefined);
    }
  });

  test('Clustering picker assigns nodes with GPU auto-override and reboots pending members', async ({ page, request }) => {
    test.setTimeout(60_000);
    const errs = trackErrors(page);
    const clusterName = 'smoke-picker';
    const cpuMac = '52:54:00:aa:bb:71';
    const gpuMac = '52:54:00:aa:bb:72';
    const nodeIDs: string[] = [];
    let clusterID: string | undefined;
    let gpuImageID: string | undefined;

    const registerOnline = async (mac: string, hostname: string, withNvidia: boolean) => {
      const checkin = await request.post('/api/v1/checkin', {
        data: {
          mac,
          arch: 'x86_64',
          hostname,
          system_uuid: `00000000-0000-0000-0000-525400aabb${mac.slice(-2)}`,
          manufacturer: 'QEMU',
          product_name: 'Standard PC (Q35)',
          cpu_model: 'Test Xeon',
          cpu_cores: 4,
          cpu_threads: 4,
          memory_mib: 4096,
          pci_devices: withNvidia
            ? [{ vendor_id: '0x10de', device_id: '0x2488', class: '0x030000', summary: 'NVIDIA RTX 3070' }]
            : [],
          nics: [{ name: 'eth0', mac, speed_mbps: 1000, link_up: true }],
          block_devices: [],
        },
      });
      expect(checkin.ok()).toBeTruthy();
      const body = (await checkin.json()) as { node_id: string; status: string };
      nodeIDs.push(body.node_id);
      if (body.status !== 'booting' && body.status !== 'online') {
        const booting = await request.patch(`/api/v1/nodes/${body.node_id}`, { data: { status: 'booting' } });
        expect(booting.ok()).toBeTruthy();
      }
      const ready = await request.post(`/api/v1/nodes/${mac}/ready`, {
        data: { ip: `192.0.2.${mac.slice(-2)}`, image: '' },
      });
      expect(ready.ok()).toBeTruthy();
      return body.node_id;
    };

    try {
      await registerOnline(cpuMac, 'picker-cpu', false);
      await registerOnline(gpuMac, 'picker-gpu', true);

      const imgRes = await request.post('/api/v1/images', {
        data: {
          name: 'smoke-k8s-nvidia',
          arch: 'x86_64',
          oci_ref: 'example.invalid/k8s-nvidia:smoke',
          tags: [
            { tag: '#k8s', required: true },
            { tag: '#nvidia', required: true },
          ],
          priority: 10,
          enabled: true,
        },
      });
      expect(imgRes.status()).toBe(201);
      gpuImageID = ((await imgRes.json()) as { id: string }).id;

      await page.goto('/clustering');
      await page.getByLabel('Cluster name').fill(clusterName);
      await page.getByLabel('Image').selectOption('default-x86_64');
      const createdCluster = page.waitForResponse(
        (r) => r.url().endsWith('/api/v1/clusters') && r.request().method() === 'POST',
      );
      await page.getByRole('button', { name: /Create cluster/ }).click();
      const clusterResp = await createdCluster;
      expect(clusterResp.ok()).toBeTruthy();
      clusterID = ((await clusterResp.json()) as { id: string }).id;

      await page.reload();
      await page.getByRole('button', { name: new RegExp(clusterName) }).click();

      // Neither node carries #k8s; wait until the GPU image option is loaded,
      // then Select all assigns CPU as control-plane and auto-selects the
      // #k8s + #nvidia image override for the GPU worker.
      await expect(page.getByLabel(`Select ${cpuMac}`)).toBeVisible();
      await expect(page.getByLabel(`Select ${gpuMac}`)).toBeVisible();
      await expect(
        page.getByLabel(`Image for ${gpuMac}`).locator(`option[value="${gpuImageID}"]`),
      ).toBeAttached();
      await page.getByRole('button', { name: 'Select all', exact: true }).click();
      await expect(page.getByLabel(`Role for ${cpuMac}`)).toHaveValue('control-plane');
      await expect(page.getByLabel(`Image for ${cpuMac}`)).toHaveValue('');
      await expect(page.getByLabel(`Role for ${gpuMac}`)).toHaveValue('worker');
      await expect(page.getByLabel(`Image for ${gpuMac}`)).toHaveValue(gpuImageID);

      await page.getByRole('button', { name: /Assign selected \(2\)/ }).click();

      const cpuRow = page.getByRole('row').filter({ hasText: cpuMac });
      const gpuRow = page.getByRole('row').filter({ hasText: gpuMac });
      await expect(cpuRow).toBeVisible();
      await expect(gpuRow).toBeVisible();
      await expect(cpuRow).toContainText('control-plane');
      await expect(gpuRow).toContainText('worker');
      await expect(gpuRow).toContainText('smoke-k8s-nvidia');

      // Reboot pending members right from /clustering and cancel one cleanly.
      const rebootPending = page.getByRole('button', { name: 'Reboot pending (2)', exact: true });
      await expect(rebootPending).toBeVisible();
      await rebootPending.click();
      const dialog = page.getByRole('dialog', { name: 'Reboot 2 cluster nodes (in-band)?', exact: true });
      await expect(dialog).toBeVisible();
      await dialog.getByRole('button', { name: 'Reboot OS', exact: true }).click();
      await expect(dialog).toHaveCount(0);

      await expect(cpuRow.getByText('Queued (≤30s)', { exact: true })).toBeVisible();
      await expect(gpuRow.getByText('Queued (≤30s)', { exact: true })).toBeVisible();

      await gpuRow.getByRole('button', { name: 'Cancel', exact: true }).click();
      await expect(gpuRow.getByText('Queued (≤30s)', { exact: true })).toHaveCount(0);
      await expect(gpuRow.getByRole('button', { name: 'Reboot OS', exact: true })).toBeVisible();

      errs.assertClean();
    } finally {
      if (clusterID) await request.delete(`/api/v1/clusters/${clusterID}`).catch(() => undefined);
      for (const id of nodeIDs) await request.delete(`/api/v1/nodes/${id}`).catch(() => undefined);
      if (gpuImageID) await request.delete(`/api/v1/images/${gpuImageID}`).catch(() => undefined);
    }
  });

  test('Inventory bulk bar updates tags, image pins, disabled re-enable, and online reboots', async ({
    page,
    request,
  }) => {
    test.setTimeout(60_000);
    const errs = trackErrors(page);
    const onlineMac = '52:54:00:aa:bb:81';
    const disabledMac = '52:54:00:aa:bb:82';
    const nodeIDs: string[] = [];

    const registerNode = async (mac: string, hostname: string) => {
      const checkin = await request.post('/api/v1/checkin', {
        data: {
          mac,
          arch: 'x86_64',
          hostname,
          system_uuid: `00000000-0000-0000-0000-525400aabb${mac.slice(-2)}`,
          manufacturer: 'QEMU',
          product_name: 'Standard PC (Q35)',
          cpu_model: 'Test Xeon',
          cpu_cores: 2,
          cpu_threads: 2,
          memory_mib: 2048,
          pci_devices: [],
          nics: [{ name: 'eth0', mac, speed_mbps: 1000, link_up: true }],
          block_devices: [],
        },
      });
      expect(checkin.ok()).toBeTruthy();
      const body = (await checkin.json()) as { node_id: string; status: string };
      nodeIDs.push(body.node_id);
      return body;
    };

    try {
      const n1 = await registerNode(onlineMac, 'bulk-online');
      if (n1.status !== 'booting' && n1.status !== 'online') {
        expect((await request.patch(`/api/v1/nodes/${n1.node_id}`, { data: { status: 'booting' } })).ok()).toBeTruthy();
      }
      expect(
        (await request.post(`/api/v1/nodes/${onlineMac}/ready`, { data: { ip: '192.0.2.81', image: 'default-x86_64' } })).ok(),
      ).toBeTruthy();

      const n2 = await registerNode(disabledMac, 'bulk-disabled');
      expect((await request.patch(`/api/v1/nodes/${n2.node_id}`, { data: { status: 'disabled' } })).ok()).toBeTruthy();

      await page.goto('/inventory');
      const table = page.locator('table');
      const row1 = table.getByRole('row').filter({ hasText: onlineMac });
      const row2 = table.getByRole('row').filter({ hasText: disabledMac });
      await expect(row1).toBeVisible();
      await expect(row2).toBeVisible();

      // Selecting checkboxes must not open the Node Inspector drawer.
      await table.getByLabel(`Select ${onlineMac}`).check();
      await table.getByLabel(`Select ${disabledMac}`).check();
      await expect(page.locator('aside[role="dialog"]')).toHaveCount(0);

      const bar = page.getByLabel('Bulk node actions');
      await expect(bar).toBeVisible();
      await expect(bar).toContainText('2 selected');

      // Bulk Add tag and Remove tag.
      await bar.getByLabel('Bulk add tag').fill('#rack-smoke');
      await bar.getByRole('button', { name: 'Add tag', exact: true }).click();
      await expect(row1).toContainText('#rack-smoke');
      await expect(row2).toContainText('#rack-smoke');

      await bar.getByLabel('Bulk remove tag').selectOption('#rack-smoke');
      await bar.getByRole('button', { name: 'Remove', exact: true }).click();
      await expect(row1).not.toContainText('#rack-smoke');
      await expect(row2).not.toContainText('#rack-smoke');

      // Bulk Pin image to ready default-x86_64, then clear back to Auto.
      await bar.getByLabel('Bulk pin image').selectOption('default-x86_64');
      await bar.getByRole('button', { name: 'Apply', exact: true }).click();
      await expect(row1).toContainText('default-x86_64');
      await expect(row2).toContainText('default-x86_64');

      await bar.getByLabel('Bulk pin image').selectOption('');
      await bar.getByRole('button', { name: 'Apply', exact: true }).click();
      await expect(row1).toContainText('auto');
      await expect(row2).toContainText('auto');

      // Bulk Enable re-enables disabled node via disabled -> discovering (200 OK).
      const reEnable = page.waitForResponse(
        (r) => r.url().endsWith(`/api/v1/nodes/${n2.node_id}`) && r.request().method() === 'PATCH',
      );
      await bar.getByRole('button', { name: 'Enable', exact: true }).click();
      expect((await reEnable).status()).toBe(200);
      await expect(row2).toContainText('discovering');

      // Bulk Reboot OS queues only the 1 online node and skips the non-online node.
      await bar.getByRole('button', { name: 'Reboot OS', exact: true }).click();
      const rebootDialog = page.getByRole('dialog', { name: 'Reboot 1 online node (in-band)?', exact: true });
      await expect(rebootDialog).toBeVisible();
      await expect(rebootDialog).toContainText('1 selected node is non-online');
      await rebootDialog.getByRole('button', { name: 'Reboot OS', exact: true }).click();
      await expect(rebootDialog).toHaveCount(0);

      const cancelReboots = bar.getByRole('button', { name: 'Cancel reboots (1)', exact: true });
      await expect(cancelReboots).toBeVisible();
      await cancelReboots.click();
      await expect(cancelReboots).toHaveCount(0);

      errs.assertClean();
    } finally {
      for (const id of nodeIDs) await request.delete(`/api/v1/nodes/${id}`).catch(() => undefined);
    }
  });

  test('Theme toggle switches University Workbench light and dark modes and persists', async ({ page }) => {
    const errs = trackErrors(page);
    await page.goto('/');

    const toggle = page.getByRole('button', { name: /Switch to (dark|light) mode/ });
    await expect(toggle).toBeVisible();

    const firstLabel = (await toggle.textContent())?.trim();
    const expectedNextMode = firstLabel === 'Dark' ? 'dark' : 'light';

    await toggle.click();
    await expect.poll(() => page.evaluate(() => document.documentElement.dataset.mode)).toBe(expectedNextMode);
    await expect.poll(() => page.evaluate(() => localStorage.getItem('ff-theme'))).toBe(expectedNextMode);

    await page.reload();
    await expect.poll(() => page.evaluate(() => document.documentElement.dataset.mode)).toBe(expectedNextMode);

    const expectedSecondMode = expectedNextMode === 'dark' ? 'light' : 'dark';
    await page.getByRole('button', { name: /Switch to (dark|light) mode/ }).click();
    await expect.poll(() => page.evaluate(() => document.documentElement.dataset.mode)).toBe(expectedSecondMode);
    await expect.poll(() => page.evaluate(() => localStorage.getItem('ff-theme'))).toBe(expectedSecondMode);

    errs.assertClean();
  });
});
