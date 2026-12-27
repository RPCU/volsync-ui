const $ = (id) => document.getElementById(id)
const ICONS = {
  sun: '<circle cx="12" cy="12" r="4"/><path d="M12 2v2m0 16v2M4.9 4.9l1.4 1.4m11.4 11.4 1.4 1.4M2 12h2m16 0h2M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4"/>',
  close: '<path d="M6 6l12 12M18 6 6 18"/>',
  back: '<path d="M15 5l-7 7 7 7"/>',
  folder: '<path d="M3 7a2 2 0 0 1 2-2h4l2 2.5h8a2 2 0 0 1 2 2V17a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z"/>',
  file: '<path d="M14 3H7a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V8z"/><path d="M14 3v5h5"/>',
  download: '<path d="M12 4v11m0 0 4.5-4.5M12 15l-4.5-4.5M5 20h14"/>',
  pin: '<path d="M9 3h6l-1 6 4 4v2H6v-2l4-4zM12 15v6"/>',
  restore: '<path d="M4 12a8 8 0 1 0 2.6-5.9L4 8.5M4 4v4.5h4.5M12 8v4.5l3 1.5"/>',
  trash: '<path d="M4 7h16M10 11v6m4-6v6M6 7l1 13h10l1-13M9 7V4h6v3"/>',
}
// Markup is only ever built from these constants; names from the cluster or
// from a backup always go through textContent.
function icon(name) {
  const t = document.createElement('template')
  t.innerHTML = `<svg class="i" viewBox="0 0 24 24" aria-hidden="true">${ICONS[name]}</svg>`
  return t.content.firstChild
}
function el(tag, props = {}, ...children) {
  const n = document.createElement(tag)
  for (const [k, v] of Object.entries(props)) {
    if (v === undefined || v === null || v === false) continue
    if (k.startsWith('on')) n.addEventListener(k.slice(2), v)
    else if (k === 'class') n.className = v
    else n.setAttribute(k, v === true ? '' : v)
  }
  n.append(...children.flat().filter((c) => c !== null && c !== undefined && c !== false))
  return n
}

// Wording
const LANG = 'en-GB'
const dateTime = new Intl.DateTimeFormat(LANG, { weekday: 'short', day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' })
const clock = new Intl.DateTimeFormat(LANG, { hour: '2-digit', minute: '2-digit' })
const relative = new Intl.RelativeTimeFormat('en', { numeric: 'auto' })
const plural = (n, one, many = `${one}s`) => `${n} ${n === 1 ? one : many}`
function ago(value) {
  const s = (new Date(value) - Date.now()) / 1000
  for (const [unit, size] of [['day', 86400], ['hour', 3600], ['minute', 60]]) {
    if (Math.abs(s) >= size) return relative.format(Math.round(s / size), unit)
  }
  return s > 0 ? 'in a moment' : 'just now'
}
function bytes(n) {
  if (n < 1000) return `${n} B`
  const units = ['kB', 'MB', 'GB', 'TB']
  let i = -1
  do { n /= 1000; i++ } while (n >= 999.5 && i < units.length - 1)
  return `${n < 10 ? n.toFixed(1) : Math.round(n)} ${units[i]}`
}
function schedule(cron) {
  const m = /^(\d+) (\d+) \* \* \*$/.exec(cron)
  if (!m) return cron ? `${cron} (UTC)` : 'None'
  const d = new Date()
  d.setUTCHours(+m[2], +m[1], 0, 0)
  return `Every day at ${clock.format(d)}`
}
function retention(r) {
  const parts = ['hourly', 'daily', 'weekly', 'monthly', 'yearly'].filter((k) => r[k]).map((k) => `${r[k]} ${k}`)
  if (r.last) parts.unshift(`last ${r.last}`)
  if (r.within) parts.push(`within ${r.within}`)
  return parts.join(', ') || 'Everything'
}
const title = (v) => v.database ? v.name.replace(/^postgres-/, '') : v.name
const typed = (v) => v.database || v.name // to confirm a restore
const kind = (v) => v.database ? 'Database' : 'Volume'
const things = (list) => {
  const db = list.filter((v) => v.database).length
  return [list.length - db && plural(list.length - db, 'volume'), db && plural(db, 'database')].filter(Boolean).join(' and ')
}
const busy = (v) => v.running || v.restore?.running
// A finished restore is worth telling for a week.
const recent = (r) => !r.running && Date.now() - new Date(r.ended) < 7 * 86400e3

function state(v) {
  if (v.restore?.running) return ['run', 'Restoring']
  if (v.running) return ['run', 'Running']
  if (v.result === 'Failed' || v.message) return ['bad', 'Failed']
  if (v.unreadable) return ['bad', 'Unreadable']
  if (v.restore?.failed && recent(v.restore)) return ['bad', 'Restore failed']
  if (v.paused) return ['off', 'Paused']
  if (!v.lastSync || (v.loaded && !v.copies)) return ['warn', 'No backup']
  // The next run is long due and did not happen.
  if (v.nextSync && Date.now() - new Date(v.nextSync) > 3 * 3600e3) return ['warn', 'Late']
  return ['good', 'Protected']
}
const attention = (v) => ['bad', 'warn'].includes(state(v)[0])

// Server
async function api(path, method = 'GET') {
  let res
  try { res = await fetch(path, { method }) } catch { throw new Error('The server did not answer. Is the VPN on?') }
  if (res.status === 401) { location.href = '/auth/login'; return new Promise(() => {}) }
  const body = await res.json().catch(() => ({}))
  if (!res.ok) throw new Error(body.error || `The server answered ${res.status}.`)
  return body
}
const base = (v) => `/api/volumes/${encodeURIComponent(v.namespace)}/${encodeURIComponent(v.name)}/backups`
const key = (v) => `${v.namespace}/${v.name}`

const FILTERS = { all: () => true, volumes: (v) => !v.database, databases: (v) => !!v.database, running: busy, attention }
let volumes = null
let filter = 'all'
let open = null // { key, view: 'backups' | 'files', snaps, snap, path, files, error }
const starting = new Set()

function toast(text, bad) {
  const t = el('div', { class: bad ? 'toast bad' : 'toast' }, text)
  // An open dialog covers the page: show the message inside it.
  const host = $('confirm').open ? $('confirm') : $('drawer').open ? $('drawer') : document.body
  host.append($('toasts'))
  $('toasts').append(t)
  setTimeout(() => t.remove(), bad ? 8000 : 4500)
}

// Volumes
function avatar(v) {
  const app = title(v).split('-')[0]
  const img = el('img', { src: `https://cdn.jsdelivr.net/gh/homarr-labs/dashboard-icons/webp/${encodeURIComponent(app)}.webp`, alt: '', loading: 'lazy' })
  img.addEventListener('error', () => img.remove())
  return el('span', { class: 'app', 'aria-hidden': 'true' }, app[0], img)
}
const avatars = new Map()
function keptAvatar(v) {
  if (!avatars.has(key(v))) avatars.set(key(v), avatar(v))
  return avatars.get(key(v))
}
function backupButton(v, cls = 'btn') {
  const wait = v.running || starting.has(key(v))
  return el('button', { class: cls, type: 'button', disabled: wait || busy(v) || v.paused, 'data-key': `run ${key(v)}`, 'aria-label': `Back up ${title(v)} now`, onclick: () => create(v) },
    wait ? 'Backing up…' : 'Back up now')
}
function row(v) {
  const [tone, label] = state(v)
  return el('div', { class: 'row' },
    el('div', { class: 'vol' }, keptAvatar(v),
      el('div', {}, el('button', { type: 'button', 'data-key': `open ${key(v)}`, onclick: () => show(v) }, title(v)), el('span', { class: 'sub' }, `${kind(v)} · ${v.namespace}`))),
    el('span', { class: `pill ${tone}` }, label),
    el('div', { class: 'when' }, v.newest ? ago(v.newest) : v.loaded ? 'Never' : '…', el('span', { class: 'sub' }, 'Last backup')),
    el('div', { class: 'hide' }, v.running ? 'Now' : v.nextSync ? ago(v.nextSync) : 'Not planned', el('span', { class: 'sub' }, 'Next backup')),
    el('div', { class: 'hide num' }, v.copies ? bytes(v.size) : '–', el('span', { class: 'sub' }, v.loaded ? plural(v.copies, 'copy', 'copies') : '…')),
    backupButton(v))
}

// Redraws a container without losing the keyboard focus.
function redraw(node, ...children) {
  const focused = node.contains(document.activeElement) ? document.activeElement.dataset.key : null
  node.replaceChildren(...children)
  if (focused) [...node.querySelectorAll('[data-key]')].find((n) => n.dataset.key === focused)?.focus({ preventScroll: true })
}

// Leaves the text alone when it is the same: screen readers announce changes.
function say(id, text) {
  if ($(id).textContent !== text) $(id).textContent = text
}

function draw() {
  const problems = volumes.filter(attention)
  const running = volumes.filter(busy)
  const reading = volumes.some((v) => !v.loaded)
  const next = volumes.filter((v) => v.nextSync && new Date(v.nextSync) > Date.now()).map((v) => v.nextSync).sort()[0]
  $('hero').dataset.state = problems.length ? 'bad' : 'good'
  say('headline', !volumes.length ? 'Nothing is backed up yet'
    : problems.length ? `${things(problems)} ${problems.length === 1 ? 'needs' : 'need'} attention`
      : `${things(volumes)} are backed up`)
  say('subline', problems.length ? problems.slice(0, 4).map(title).join(', ') + (problems.length > 4 ? '…' : '')
    : running.length ? `${running.map(title).join(', ')} running now`
      : next ? `Next backup ${ago(next)}, at ${clock.format(new Date(next))}` : 'Encrypted and stored off-site')
  const stat = (label, value) => el('div', {}, el('dt', {}, label), el('dd', {}, value))
  const sum = (f) => volumes.reduce((n, v) => n + f(v), 0)
  $('stats').replaceChildren(
    stat('Copies stored', reading ? '…' : String(sum((v) => v.copies))),
    stat('Kept for good', reading ? '…' : String(sum((v) => v.kept))),
    stat('Data protected', reading ? '…' : bytes(sum((v) => v.size))))

  const chips = [['all', 'All', volumes.length], ['volumes', 'Volumes', volumes.filter((v) => !v.database).length], ['databases', 'Databases', volumes.filter((v) => v.database).length], ['attention', 'Needs attention', problems.length], ['running', 'Running', running.length]]
  redraw($('chips'), ...chips.map(([id, label, n]) => el('button', {
    class: 'chip', type: 'button', 'data-key': id, 'aria-pressed': String(filter === id), onclick: () => { filter = id; draw() },
  }, `${label} ${n}`)))

  const text = $('search').value.trim().toLowerCase()
  const shown = volumes.filter((v) => key(v).includes(text) && FILTERS[filter](v))
  redraw($('list'), ...(shown.length ? shown.map(row) : [el('p', { class: 'empty' },
    text ? `Nothing matches “${text}”.` : filter === 'attention' ? 'Nothing needs attention.' : filter === 'running' ? 'Nothing is running.' : 'Volumes and databases appear here once Git defines a backup for them.')]))
}

let timer
async function refresh() {
  clearTimeout(timer)
  let ended = false // its new backup is only being read now
  try {
    const before = new Map((volumes || []).map((v) => [key(v), v]))
    volumes = await api('/api/volumes')
    draw()
    for (const v of volumes) {
      if (busy(before.get(key(v)) || {}) && !busy(v)) ended = true
      if (before.get(key(v))?.running && !v.running) {
        toast(v.result === 'Failed' ? `The backup of ${title(v)} failed.` : `${title(v)} is backed up.`, v.result === 'Failed')
        if (open?.key === key(v)) loadBackups(v)
      }
      if (before.get(key(v))?.restore?.running && !v.restore?.running) {
        toast(v.restore?.failed ? `The restore of ${title(v)} failed.` : `${title(v)} is restored.`, v.restore?.failed)
        if (open?.key === key(v)) loadBackups(v)
      }
    }
    if (open?.view === 'backups') drawDrawer()
  } catch (e) {
    if (volumes) toast(e.message, true)
    else {
      $('hero').dataset.state = 'bad'
      $('headline').textContent = 'The backups can’t be read'
      $('subline').textContent = e.message
      $('list').replaceChildren(el('p', { class: 'empty' }, 'Trying again in a few seconds.'))
    }
  }
  const soon = !volumes || ended || starting.size || volumes.some((v) => busy(v) || !v.loaded)
  timer = setTimeout(refresh, soon ? 2000 : 30000)
}

async function create(v) {
  starting.add(key(v))
  draw()
  if (open?.view === 'backups') drawDrawer()
  try {
    await api(base(v), 'POST')
    toast(`Backing up ${title(v)}…`)
  } catch (e) { toast(e.message, true) }
  starting.delete(key(v))
  refresh()
}

// One volume
const current = () => volumes.find((v) => key(v) === open?.key)
function show(v) {
  open = { key: key(v), view: 'backups', snaps: null }
  drawDrawer()
  $('drawer').showModal()
  $('drawer').scrollTop = 0
  loadBackups(v)
}
async function loadBackups(v) {
  const me = open
  try { me.snaps = await api(base(v)); me.error = null } catch (e) { me.error = e.message }
  if (open === me) drawDrawer()
}
function closeButton() {
  return el('button', { class: 'icon-btn', type: 'button', 'data-key': 'close', 'aria-label': 'Close', onclick: () => $('drawer').close() }, icon('close'))
}
function drawDrawer() {
  const v = current()
  if (!v) { $('drawer').close(); return }
  const details = $('drawer').querySelector('details')?.open
  redraw($('drawer'), ...(open.view === 'files' ? filesView(v) : backupsView(v)), ...[$('toasts')].filter((t) => $('drawer').contains(t)))
  if (details && $('drawer').querySelector('details')) $('drawer').querySelector('details').open = true
}
function backupsView(v) {
  const [tone, label] = state(v)
  const fact = (name, value) => el('div', {}, el('dt', {}, name), el('dd', {}, value))
  let list
  if (open.error) list = el('p', { class: 'alert' }, open.error)
  else if (!open.snaps) list = el('div', { class: 'items' }, el('div', { class: 'skel' }), el('div', { class: 'skel' }), el('div', { class: 'skel' }))
  else if (!open.snaps.length) list = el('p', { class: 'sub' }, 'No backup yet. Make the first one now, or wait for the schedule.')
  else list = el('ul', { class: 'items' }, open.snaps.map((s) => snapRow(v, s)))
  return [
    el('div', { class: 'd-head' }, avatar(v),
      el('div', {}, el('h2', { id: 'drawer-title' }, title(v)), el('span', { class: 'sub' }, v.database ? `Postgres database “${v.database}”` : v.pvc === v.name ? `Volume · ${v.namespace}` : `Volume “${v.pvc}” · ${v.namespace}`)),
      el('span', { class: `pill ${tone}` }, label), closeButton()),
    el('div', { class: 'd-body' }, v.restore ? restoreNote(v) : null,
      (v.result === 'Failed' || v.message) && !v.running ? el('p', { class: 'alert' }, v.message || 'The last backup failed. The log below says why.') : null,
      el('dl', { class: 'facts' },
        fact('Schedule', schedule(v.schedule)), fact('Next backup', v.nextSync && !v.running ? dateTime.format(new Date(v.nextSync)) : v.running ? 'Running now' : 'Not planned'),
        fact('Retention', retention(v.retention)), fact('Last run took', v.duration || '–')),
      el('div', { class: 'd-act' }, backupButton(v, 'btn primary'),
        el('span', { class: 'sub' }, 'Only the day’s last backup stays after cleanup. Pin one to keep it.')),
      el('section', {}, el('h3', {}, 'Backups'), list),
      v.log ? el('details', {}, el('summary', {}, 'Log of the last run'), el('pre', {}, v.log)) : null),
  ]
}
function restoreNote(v) {
  const r = v.restore
  const from = open.snaps?.find((s) => s.id === r.snapshot || (r.taken && s.time === r.taken))
  const source = from ? `the backup of ${dateTime.format(new Date(from.time))}` : 'a backup'
  if (r.running && !v.database) return el('p', { class: 'alert info' }, el('strong', {}, `Restoring ${source}. `), STEPS[r.step] || '', ' You can close this page.')
  if (r.running) return el('p', { class: 'alert info' }, el('strong', {}, `Restoring ${source}`), ' The current state is saved first, then replaced in one go.')
  if (!recent(r)) return null
  if (r.failed) return el('div', { class: 'alert' }, el('strong', {}, `The restore failed ${ago(r.ended)}. ${v.database ? 'The database was not changed.' : ''}`), r.message ? el('pre', {}, r.message) : null)
  return el('p', { class: 'alert info' }, el('strong', {}, `Restored from ${source}, ${ago(r.ended)}.`),
    v.database ? ' To undo it, restore the backup marked “Before restore”. Restart the app if it misbehaves, above all if it was updated since that backup.'
      : ' To undo it, restore the backup marked “Before restore”.')
}
const STEPS = {
  stopping: 'Step 1 of 4: stopping the app.',
  saving: 'Step 2 of 4: backing up the current state.',
  restoring: 'Step 3 of 4: putting the files back.',
  starting: 'Step 4 of 4: starting the app.',
}
function snapRow(v, s) {
  const when = dateTime.format(new Date(s.time))
  const act = (name, title, handler, more = {}) => el('button', { class: 'icon-btn', type: 'button', title, 'aria-label': `${title}: ${when}`, 'data-key': `${name} ${s.id}`, disabled: s.busy, onclick: handler, ...more }, icon(name))
  return el('li', { class: 'snap', 'aria-busy': s.busy ? 'true' : null },
    el('div', {}, el('strong', {}, when), s.kept ? el('span', { class: 'tag' }, s.safety ? 'Before restore' : 'Kept') : null,
      el('span', { class: 'sub num' }, `${ago(s.time)} · ${bytes(s.size)}${v.database ? '' : ` · ${plural(s.files, 'file')}`}`)),
    act('restore', 'Restore this backup', () => confirmRestore(v, s), { disabled: s.busy || busy(v) }),
    v.database ? [
      downloadLink(v, s, `/dump/${v.database}.dump`, false, 'Download the dump', when),
    ] : [
      act('folder', 'Browse files', () => browse(v, s, '/')),
      downloadLink(v, s, '/', true, 'Download everything (.zip)', when),
    ],
    act('pin', s.kept ? 'Stop keeping' : 'Keep until deleted', () => keep(v, s), { 'aria-pressed': String(s.kept), disabled: s.busy || v.restore?.running }),
    act('trash', 'Delete', () => confirmDelete(v, s), { class: 'icon-btn delete', disabled: s.busy || v.restore?.running }))
}
function downloadLink(v, s, path, dir, title, what) {
  const q = new URLSearchParams({ path, ...(dir && { dir: '1' }) })
  return el('a', { class: 'icon-btn', href: `${base(v)}/${s.id}/download?${q}`, download: '', title, 'aria-label': `${title}: ${what}` }, icon('download'))
}
async function write(v, s, method, suffix, done) {
  s.busy = true
  drawDrawer()
  try { await api(`${base(v)}/${s.id}${suffix}`, method); toast(done) } catch (e) { toast(e.message, true) }
  s.busy = false
  if (open?.key === key(v)) await loadBackups(v)
  refresh()
}
const keep = (v, s) => write(v, s, s.kept ? 'DELETE' : 'PUT', '/kept', s.kept ? 'The normal cleanup applies to it again.' : 'Kept until you delete it.')

function confirmDelete(v, s) {
  const last = open.snaps.length === 1
  const box = $('confirm')
  box.replaceChildren(
    el('h2', { id: 'confirm-title' }, 'Delete this backup?'),
    el('p', {}, `${title(v)}, ${dateTime.format(new Date(s.time))}. This can’t be undone. The app’s live data isn’t touched.`),
    ...(last ? [el('p', { class: 'strong' }, 'It is the only one. Nothing will be left to restore from.')] : []),
    el('div', { class: 'modal-act' },
      el('button', { class: 'btn', type: 'button', autofocus: true, onclick: () => box.close() }, 'Cancel'),
      el('button', { class: 'btn danger', type: 'button', onclick: () => { box.close(); write(v, s, 'DELETE', '', 'Backup deleted.') } }, 'Delete backup')))
  box.showModal()
}

function confirmRestore(v, s) {
  const box = $('confirm')
  const input = el('input', { type: 'text', id: 'confirm-name', autocomplete: 'off', spellcheck: 'false', autofocus: true })
  const go = el('button', { class: 'btn danger', type: 'submit', disabled: true }, 'Replace and restore')
  input.addEventListener('input', () => { go.disabled = input.value.trim() !== typed(v) })
  const form = el('form', { onsubmit: (e) => { e.preventDefault(); if (!go.disabled) { box.close(); restore(v, s) } } },
    el('h2', { id: 'confirm-title' }, `Put ${title(v)} back to ${dateTime.format(new Date(s.time))}?`),
    el('p', {}, `Everything the app saved since then (${ago(s.time)}) is replaced.`),
    ...(v.database ? [el('p', {}, 'The current state is backed up first, so you can undo this. If anything goes wrong, the database stays as it is. Stop the app before if you can: what it writes meanwhile is lost.')] : [
      el('p', { class: 'strong' }, 'The app is stopped for a few minutes, then started again.'),
      el('p', {}, 'Its current files are backed up first, so you can undo this. If the app also has a database, that is a separate backup: restore both to the same day.'),
    ]),
    el('label', { for: 'confirm-name' }, 'Type ', el('code', {}, typed(v)), ' to confirm'), input,
    el('div', { class: 'modal-act' }, el('button', { class: 'btn', type: 'button', onclick: () => box.close() }, 'Cancel'), go))
  box.replaceChildren(form)
  box.showModal()
}
async function restore(v, s) {
  try {
    await api(`${base(v)}/${s.id}/restore?${new URLSearchParams({ confirm: typed(v) })}`, 'POST')
    toast(`Restoring ${title(v)}…`)
  } catch (e) { toast(e.message, true) }
  $('drawer').scrollTop = 0
  refresh()
}

// Files of a backup
async function browse(v, s, path) {
  const me = open = { ...open, view: 'files', snap: s, path, files: null, error: null }
  drawDrawer()
  $('drawer').scrollTop = 0
  try { me.files = await api(`${base(v)}/${s.id}/files?${new URLSearchParams({ path })}`) } catch (e) { me.error = e.message }
  if (open === me) drawDrawer()
}
function filesView(v) {
  const { snap, path, files, error } = open
  const parts = ['', ...path.split('/').filter(Boolean)] // the first one is the root
  const crumbs = parts.flatMap((p, i) => {
    const name = i === 0 ? v.name : p
    const to = parts.slice(0, i + 1).join('/') || '/'
    return [i ? '/' : null, i === parts.length - 1 ? el('span', { 'aria-current': 'page' }, name) : el('button', { type: 'button', onclick: () => browse(v, snap, to) }, name)]
  })
  let list
  if (error) list = el('p', { class: 'alert' }, error)
  else if (!files) list = el('div', { class: 'items' }, el('div', { class: 'skel' }), el('div', { class: 'skel' }), el('div', { class: 'skel' }))
  else if (!files.length) list = el('p', { class: 'sub' }, 'This folder is empty.')
  else list = el('ul', { class: 'items' }, files.map((f) => el('li', {},
    f.dir ? el('button', { class: 'file', type: 'button', onclick: () => browse(v, snap, f.path) }, icon('folder'), el('span', {}, f.name))
      : el('div', { class: 'file' }, icon('file'), el('span', {}, f.name, el('span', { class: 'sub num' }, `${bytes(f.size)} · ${dateTime.format(new Date(f.time))}`))),
    downloadLink(v, snap, f.path, f.dir, f.dir ? 'Download folder (.zip)' : 'Download file', f.name))))
  const cut = files?.length >= 5000 // the server's maxFiles
  return [
    el('div', { class: 'd-head' },
      el('button', { class: 'icon-btn', type: 'button', 'aria-label': 'Back to the backups', onclick: () => { open = { ...open, view: 'backups', error: null }; drawDrawer(); loadBackups(v) } }, icon('back')),
      el('div', {}, el('h2', { id: 'drawer-title' }, dateTime.format(new Date(snap.time))), el('span', { class: 'sub' }, `Files of ${v.name}`)),
      downloadLink(v, snap, path, true, 'Download this folder (.zip)', path), closeButton()),
    el('div', { class: 'd-body' }, el('section', {}, el('nav', { class: 'crumbs', 'aria-label': 'Folder' }, crumbs), list,
      cut ? el('p', { class: 'sub' }, 'Only the first 5000 are shown. Download the folder to get everything.') : null)),
  ]
}

// Start
$('drawer').addEventListener('close', () => { open = null; document.body.append($('toasts')) })
$('confirm').addEventListener('close', () => { ($('drawer').open ? $('drawer') : document.body).append($('toasts')) })
for (const d of [$('drawer'), $('confirm')]) d.addEventListener('click', (e) => { if (e.target === d) {
  const r = d.getBoundingClientRect()
  if (e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom) d.close()
} })
$('search').addEventListener('input', () => volumes && draw())
$('theme').append(icon('sun'))
$('theme').addEventListener('click', () => {
  const now = document.documentElement.dataset.theme || (matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark')
  const next = now === 'light' ? 'dark' : 'light'
  document.documentElement.dataset.theme = next
  localStorage.setItem('theme', next)
})
document.addEventListener('visibilitychange', () => { if (!document.hidden) refresh() })
$('list').replaceChildren(...Array.from({ length: 6 }, () => el('div', { class: 'skel' })))
api('/api/me').then((me) => { $('who').textContent = me.name; $('demo').hidden = !me.demo }).catch(() => {})
refresh()
