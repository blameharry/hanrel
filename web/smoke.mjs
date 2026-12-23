// One walk through the dashboard in a real browser, against a real hanrel.
// TestDashboard (test/e2e/browser_test.go) starts the server and runs this:
//   node smoke.mjs CONFIG   with CONFIG = {url, token, project, repo, shots}
// It ends with 0 if every step worked. If one did not, it says which, keeps a
// picture of the page in shots, and ends with 1.
import { chromium } from 'playwright-core'

const { url, token, project, repo, shots } = JSON.parse(process.argv[2])
const owner = { name: 'Olive Ortega', email: 'olive@example.com', password: 'correct horse battery' }
const secret = 'topsecretvalue'

const browser = await chromium.launch({
  // Apps are reached by their own name, like a visitor does.
  args: ['--host-resolver-rules=MAP *.localtest 127.0.0.1'],
})
const context = await browser.newContext({ viewport: { width: 1280, height: 900 } })
context.setDefaultTimeout(20_000)
const page = await context.newPage()

// What a person would not see: a script that threw, or a file or style that
// the Content-Security-Policy refused. Chromium also logs two answers that the
// dashboard expects: nobody is signed in, and no bucket for backups is set.
const wrong = []
const expected = /status of 401|status of 404 .*\/backup-target$/
page.on('pageerror', (e) => wrong.push(e.message))
page.on('console', (m) => {
  const said = `${m.text()} ${m.location().url}`
  if (m.type() === 'error' && !expected.test(said)) wrong.push(said)
})

const button = (name, exact = true) => page.getByRole('button', { name, exact })
const link = (name, exact = true) => page.getByRole('link', { name, exact })
const tab = (name) => page.getByRole('navigation', { name: 'Project' }).getByRole('link', { name, exact: true })
const field = (name) => page.getByLabel(name, { exact: true })
const log = (name, text) => page.getByRole('log', { name }).filter({ hasText: text }).waitFor()
const deploys = page.locator('ol.deploys > li')

/** On the page of a deploy: waits for its end, which must be a good one. */
async function live(minutes) {
  const end = page.getByText(/^(Live: traffic goes here|Never went live)/)
  await end.waitFor({ timeout: minutes * 60_000 })
  const said = await end.innerText()
  if (!said.startsWith('Live')) throw new Error(`the deploy failed: ${await page.getByRole('alert').allInnerTexts()}\n${await page.getByRole('log').innerText()}`)
}

/** Opens the app with the link the dashboard has for it. */
async function app(opener, want) {
  const [visit] = await Promise.all([context.waitForEvent('page'), opener.click()])
  await visit.waitForLoadState()
  const got = await visit.locator('body').innerText()
  if (got !== want) throw new Error(`${visit.url()} says ${JSON.stringify(got)}, not ${JSON.stringify(want)}`)
  await visit.close()
}

const steps = {
  'set up the owner': async () => {
    await page.goto(url)
    await field('Admin token').fill(token)
    await field('Your name').fill(owner.name)
    await field('Email').fill(owner.email)
    await field('Password').fill(owner.password)
    await button('Create Owner Account').click()
    await page.getByText('Nothing is running yet').waitFor()
  },
  'sign out': signOut,
  'sign in': async () => {
    await field('Email').fill(owner.email)
    await field('Password').fill(owner.password)
    await button('Sign In').click()
    await link('Deploy a Repo').click()
  },
  'import a repo': async () => {
    await button(`Deploy ${repo}`).click()
    await field('Project name').fill(project)
    await page.getByRole('dialog').getByRole('button', { name: 'Deploy', exact: true }).click()
    await page.getByRole('heading', { name: 'Timeline' }).waitFor()
  },
  'watch it build and go live': async () => {
    await log('Build log', 'hanrel: ')
    await live(5)
    await button('Build').click()
    await log('Build log', 'hanrel: ')
  },
  'open the app': () => app(link('Visit'), 'version=undefined'),
  'add variables': async () => {
    await link(project).first().click()
    await tab('Variables').click()
    await button('Add Variable').click()
    await field('Name').fill(`VERSION=2\nECHO_SECRET=${secret}`)
    await button('Save').click()
    await page.getByRole('heading', { name: 'ECHO_SECRET' }).waitFor()
  },
  'deploy again with them': async () => {
    await button('Redeploy').click()
    await tab('Overview').click()
    await deploys.nth(1).waitFor()
    await deploys.first().getByRole('link').first().click()
    await live(3)
    await log('Runtime log', 'secret=[redacted]')
    if ((await page.content()).includes(secret)) throw new Error('a secret is on the page')
    await app(link('Visit'), 'version=2')
  },
  'roll back': async () => {
    await link(`All deploys of ${project}`).click()
    await button('Roll back to', false).click()
    await deploys.nth(2).waitFor()
    await deploys.first().getByText('Live', { exact: true }).waitFor({ timeout: 60_000 })
    await app(page.locator('.address a'), 'version=undefined')
  },
  'create a database': async () => {
    await tab('Databases').click()
    await link('New Database').click()
    await field('Name').fill('main')
    await button('Create Database').click()
    await page.getByRole('heading', { name: 'main' }).waitFor()
    await page.getByText('Available', { exact: true }).waitFor({ timeout: 240_000 })
  },
  'sign out again': async () => {
    await signOut()
    await page.goto(`${url}/projects/${project}`)
    await button('Sign In').waitFor()
  },
}

async function signOut() {
  await button(`Account: ${owner.name}`).click()
  await button('Sign out').click()
  await page.getByRole('heading', { name: 'Sign in to hanrel' }).waitFor()
}

for (const [name, step] of Object.entries(steps)) {
  const from = Date.now()
  try {
    await step()
    if (wrong.length) throw new Error(`the browser reported: ${wrong.join('\n')}`)
    console.log(`ok    ${name} (${((Date.now() - from) / 1000).toFixed(1)} s)`)
  } catch (e) {
    console.log(`FAIL  ${name}, at ${page.url()}: ${e.message}`)
    await page.screenshot({ path: `${shots}/${name.replaceAll(' ', '-')}.png`, fullPage: true }).catch((x) => console.log(`no picture: ${x.message}`))
    process.exitCode = 1
    break
  }
}
await browser.close()
