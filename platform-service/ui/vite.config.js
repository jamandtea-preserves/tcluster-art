// Copyright 2026 Jam & Tea Studios, Inc.
// SPDX-License-Identifier: Apache-2.0

import { defineConfig } from 'vite';

export default defineConfig({
  server: {
    proxy: {
      '/api': 'http://localhost:8090',
      '/mcp': 'http://localhost:8090',
    },
  },
  define: {
    __COMMIT_SHA__: JSON.stringify(process.env.COMMIT_SHA || 'dev'),
  },
});
