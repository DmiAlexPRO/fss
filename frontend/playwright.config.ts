import { defineConfig } from '@playwright/test'

const channels = process.env.FSS_TEST_CHANNELS?.split(',').filter(Boolean)
const executablePath = process.env.FSS_TEST_BROWSER_PATH
const integration = process.env.npm_lifecycle_event === 'test:e2e:integration'

export default defineConfig({
  testDir: './test',
  testMatch: integration ? '*.integration.spec.ts' : ['sessions.spec.ts', 'workspace.spec.ts'],
  outputDir:
    process.env.FSS_TEST_OUTPUT_DIR ??
    (integration ? 'test-results/integration' : 'test-results/e2e'),
  reporter: 'list',
  workers: 2,
  use: { baseURL: 'https://fss.test', trace: integration ? 'off' : 'retain-on-failure' },
  projects: channels?.length
    ? channels.map((channel) => ({ name: channel, use: { channel } }))
    : [{ name: 'chromium', use: { launchOptions: { executablePath } } }],
})
