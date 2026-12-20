import { expect, test, type Page } from '@playwright/test';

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
  test('all 7 top-level routes render cleanly with live SSE', async ({ page }) => {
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
  });

  test('Clustering page creates cluster, toggles GPU operator, and deletes cleanly', async ({ page }) => {
    const errs = trackErrors(page);

    await page.goto('/clustering');
    await expect(page.getByRole('heading', { name: 'Clustering' })).toBeVisible();

    await page.getByLabel('Cluster name').fill('smoke-k8s');
    const select = page.getByLabel('Image');
    // Pick the first real ready image (default-x86_64 seeded from fixture bundles).
    const firstOptionVal = await select.locator('option').nth(1).getAttribute('value');
    expect(firstOptionVal).toBeTruthy();
    await select.selectOption(firstOptionVal!);

    await page.getByRole('button', { name: /Create cluster/ }).click();
    await expect(page.getByText('smoke-k8s').first()).toBeVisible();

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
});
