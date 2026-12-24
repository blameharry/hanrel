// Like Vite: what the build is told ends up in the page.
import { mkdirSync, writeFileSync } from 'node:fs'
const { VITE_API_URL: api, HANREL_SERVICE_URL: self, HANREL_ENV: env } = process.env
mkdirSync('dist')
writeFileSync('dist/index.html', JSON.stringify({ api, self, env }))
