import { chromium } from '@playwright/test';
import assert from 'node:assert/strict';

const browser = await chromium.launch({headless: true});
try {
  const context = await browser.newContext({viewport: {width: 1280, height: 800}});
  const page = await context.newPage();
  await page.goto(process.env.TERM_RELAY_DEBUG_URL || 'http://term-relay-debug.localhost:18321');
  await page.getByText('Connected', {exact: true}).waitFor();
  await page.getByRole('button', {name: 'Open terminal', exact: true}).click();
  await page.locator('.pane').waitFor();
  await page.getByRole('button', {name: 'Appearance', exact: true}).click();
  await page.locator('#appearance-theme').selectOption('ayu-light');
  await page.locator('#appearance-save').click();
  await page.waitForFunction(() => document.documentElement.dataset.theme === 'ayu-light');
  assert.equal(await page.locator('#appearance-theme').inputValue(), 'ayu-light');
  console.log('PASS: Ayu light remains selected after save');
  await context.close();
} finally {
  await browser.close();
}
