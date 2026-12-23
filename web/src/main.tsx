import { QueryClientProvider } from '@tanstack/react-query'
import { createRoot } from 'react-dom/client'
import { App } from './app.tsx'
import { makeClient } from './queries.ts'
import './styles.css'

createRoot(document.getElementById('root')!).render(<QueryClientProvider client={makeClient()}><App /></QueryClientProvider>)
