export const navIconPaths: Record<string, string> = {
  dashboard: 'M3 3h7v7H3z M14 3h7v7h-7z M3 14h7v7H3z M14 14h7v7h-7z',
  analytics: 'M4 19V5 M4 19h16 M8 15l4-5 3 2 5-6',
  chat: 'M20 11a7 7 0 0 1-7 7H8l-4 3v-5a7 7 0 1 1 16-5Z',
  sites: 'M12 3a9 9 0 1 0 0 18 9 9 0 0 0 0-18ZM3 12h18 M12 3c3 3 3 15 0 18 M12 3c-3 3-3 15 0 18',
  oauth: 'M12 3 5 6v5c0 5 3 8 7 10 4-2 7-5 7-10V6z M9 12l2 2 4-4',
  models: 'M12 3 4 7v10l8 4 8-4V7z M4 7l8 4 8-4 M12 11v10',
  routes: 'M4 6h11 M15 3l3 3-3 3 M20 18H9 M9 15l-3 3 3 3',
  'access-keys': 'M14 8a4 4 0 1 1 2 3.46L9 18H6v-3l6.54-6.54A4 4 0 0 1 14 8Z M17 7h.01',
  detection: 'M10 4a6 6 0 1 0 0 12 6 6 0 0 0 0-12ZM15 15l5 5',
  'model-health': 'M3 12h4l2-5 4 10 2-5h6',
  'developer-invocations': 'M8 7 3 12l5 5 M16 7l5 5-5 5 M14 4l-4 16',
  'usage-logs': 'M6 3h12v18H6z M9 8h6 M9 12h6 M9 16h4',
  'system-settings': 'M4 6h16 M4 12h16 M4 18h16 M8 4v4 M16 10v4 M10 16v4'
}

// Pine uses its own 24-unit rounded line set; CPA keeps the original paths.
export const pineIcons: Record<string, string> = {
  dashboard: 'M3 5a2 2 0 0 1 2-2h5v10H3zM3 17h7v4H5a2 2 0 0 1-2-2zM14 3h5a2 2 0 0 1 2 2v3h-7zM14 12h7v7a2 2 0 0 1-2 2h-5z',
  analytics: 'M4 19V12a1 1 0 0 1 1-1h2a1 1 0 0 1 1 1v7M10 19V5a1 1 0 0 1 1-1h2a1 1 0 0 1 1 1v14M16 19v-9a1 1 0 0 1 1-1h2a1 1 0 0 1 1 1v9M3 20h18',
  chat: 'M8 18.5 3.5 21l.8-5A9 8 0 1 1 8 18.5ZM8 10h8m-8 3.5h5',
  sites: 'M5 3.5h14a2 2 0 0 1 2 2v3a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-3a2 2 0 0 1 2-2ZM5 13.5h14a2 2 0 0 1 2 2v3a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-3a2 2 0 0 1 2-2ZM7 7h1M7 17h1',
  oauth: 'M15 7.5a4 4 0 1 1-8 0 4 4 0 0 1 8 0ZM3 20v-1a5 5 0 0 1 5-5h4m2 3 2.5 2.5L22 14',
  models: 'm12 3 10 5-10 5L2 8zM2 12l10 5 10-5M2 16l10 5 10-5',
  routes: 'M5 16V8m0 8a2.5 2.5 0 1 0 0 5 2.5 2.5 0 1 0 0-5ZM5 8a2.5 2.5 0 1 0 0-5 2.5 2.5 0 1 0 0 5ZM5 15c0-4 13 0 13-7m0 0a2.5 2.5 0 1 0 0-5 2.5 2.5 0 1 0 0 5Z',
  'access-keys': 'M10 13a6 6 0 1 1 3 2l-2 2H8v3H4v-4zM16.5 7.5h.01',
  detection: 'M3 8V5a2 2 0 0 1 2-2h3m8 0h3a2 2 0 0 1 2 2v3m0 8v3a2 2 0 0 1-2 2h-3m-8 0H5a2 2 0 0 1-2-2v-3m5-4 3 3 5-6',
  'model-health': 'M2 12h5l3-8 4 16 3-8h5',
  'developer-invocations': 'M5 4h14a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2ZM7 9l3 3-3 3m6 0h4',
  'usage-logs': 'M6 3h8l5 5v11a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2ZM14 3v5h5M8 12h7m-7 4h5',
  'system-settings': 'M3 7h3m6 0h9M3 17h9m6 0h3M12 7a3 3 0 1 1-6 0 3 3 0 1 1 6 0ZM18 17a3 3 0 1 1-6 0 3 3 0 1 1 6 0Z',
  panel: 'M5 4h14a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2ZM9 4v16',
  palette: 'M12 3a9 9 0 1 0 0 18c3 0-.5-3.5 2-5 1.5-1 7 1 7-5 0-4-4-8-9-8ZM7 12h.5M10 8h.5M15 8h.5M17 12h.5',
  search: 'M18 10.5a7.5 7.5 0 1 1-15 0 7.5 7.5 0 1 1 15 0ZM16 16l5 5'
}
