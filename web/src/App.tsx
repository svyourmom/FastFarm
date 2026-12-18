/**
 * App — router + global shell (docs/UI_LAYOUT.md §2):
 *
 *   ┌ HealthBar (persistent, full width) ┐
 *   ├ Sidebar │ <main> routed page </main┤
 *   └ ToastHost (global notifier)        ┘
 */

import { useEffect } from 'react';
import { Route, Routes } from 'react-router-dom';
import { startEventStream } from './api/events';
import { HealthBar } from './components/HealthBar';
import { Sidebar } from './components/Sidebar';
import { ToastHost } from './components/Toast';
import { ClusteringPage } from './pages/ClusteringPage';
import { DashboardPage } from './pages/DashboardPage';
import { ImagesPage } from './pages/ImagesPage';
import { InventoryPage } from './pages/InventoryPage';
import { LogsPage } from './pages/LogsPage';
import { PxePage } from './pages/PxePage';
import { TimePage } from './pages/TimePage';

export default function App() {
  // Keep the SSE/event store warm for the app's lifetime (idempotent).
  useEffect(() => {
    startEventStream();
  }, []);

  return (
    <div className="flex h-screen flex-col overflow-hidden">
      <HealthBar />
      <div className="flex min-h-0 flex-1">
        <Sidebar />
        <main className="min-w-0 flex-1 overflow-y-auto p-4 md:p-6">
          <Routes>
            <Route path="/" element={<DashboardPage />} />
            <Route path="/images" element={<ImagesPage />} />
            <Route path="/inventory" element={<InventoryPage />} />
            <Route path="/pxe" element={<PxePage />} />
            <Route path="/clustering" element={<ClusteringPage />} />
            <Route path="/logs" element={<LogsPage />} />
            <Route path="/time" element={<TimePage />} />
            <Route path="*" element={<DashboardPage />} />
          </Routes>
        </main>
      </div>
      <ToastHost />
    </div>
  );
}