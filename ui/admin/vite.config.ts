import { loadEnv } from 'vite';
import { defineConfig } from 'vitest/config';
import react from '@vitejs/plugin-react';
import { fileURLToPath } from 'node:url';
import { dirname, resolve } from 'node:path';

const __dirname = dirname(fileURLToPath(import.meta.url));
const monorepoRoot = resolve(__dirname, '../..');

// https://vitejs.dev/config/
export default defineConfig(({ mode }) => {
  // Per-package .env.* files are auto-loaded by Vite as defaults that travel
  // with the repo. The monorepo-root .env is gitignored and is where each
  // local clone (e.g. authproxy1, authproxy2, authproxy3 on one machine)
  // sets its own port slot. Vite's own env-loading lets process.env beat
  // .env files, so seeding process.env from the root .env up front makes
  // root values override the per-package defaults without changing envDir.
  const rootEnv = loadEnv(mode, monorepoRoot, '');
  for (const [k, v] of Object.entries(rootEnv)) {
    process.env[k] = v;
  }

  const port = Number(process.env.AUTHPROXY_ADMIN_UI_PORT) || 5174;

  // VITE_BASE_URL controls the public base path the SPA is mounted at, e.g. "/admin/".
  // Defaults to "/" so the embedded build serves at the service root; downstream
  // deployments (umbrella demo chart, customer chart at a subpath) can override.
  const base = process.env.VITE_BASE_URL || '/';

  return {
    base,
    plugins: [react()],
    // strictPort makes a port collision fail loudly instead of silently
    // shifting onto another install's slot — see the multi-clone setup above.
    server: {
      port,
      strictPort: true,
    },
    test: {
      // Tests that type into large MUI dialogs take several seconds on CI
      // runners, too close to the default limit of 5 seconds.
      testTimeout: 15_000,
    },
    build: {
      // Output into embed/dist so the Go //go:embed directive in embed/embed.go
      // can pick the build up at compile time without copying files around.
      // emptyOutDir is intentionally false: the committed .gitkeep is what
      // keeps go:embed happy on a fresh checkout, and Vite's default cleanup
      // would delete it.
      outDir: 'embed/dist',
      emptyOutDir: false,
    },
    resolve: {
      alias: [
        { find: '@authproxy/api', replacement: resolve(__dirname, '../../sdks/js/src') },
      ],
    },
  };
});
