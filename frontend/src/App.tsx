import { lazy, Suspense, useEffect, useMemo, useRef, useState } from 'react'
import Cookies from 'js-cookie'
import MigrationDialog, { type ImportReceipt } from './MigrationDialog'
import {
  Alert,
  AppBar,
  Box,
  Button,
  Checkbox,
  Chip,
  CircularProgress,
  Container,
  Dialog,
  DialogActions,
  DialogContent,
  DialogContentText,
  DialogTitle,
  Divider,
  FormControl,
  FormControlLabel,
  InputLabel,
  List,
  ListItemButton,
  ListItemText,
  MenuItem,
  Paper,
  Select,
  Stack,
  Switch,
  TextField,
  Toolbar,
  Tooltip,
  Typography,
} from '@mui/material'
import { Terminal } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import '@xterm/xterm/css/xterm.css'

type RestartPolicy = 'never' | 'always' | 'unless-stopped' | 'on-failure'

type Script = {
  id: string
  name: string
  workDir: string
  content: string
  autoStart: boolean
  restartPolicy: RestartPolicy
  createdAt: string
  updatedAt: string
  status: string
  pid?: number
  startedAt?: string
}

type LogEntry = {
  timestamp: string
  source: string
  message: string
}

type ScriptForm = {
  name: string
  workDir: string
  content: string
  autoStart: boolean
  restartPolicy: RestartPolicy
}

type Config = {
  port: number
  name: string
}

type ServiceStatus = {
  type: string
  installed: boolean
  userExists: boolean
  unitPath: string
  canInstall: boolean
}

const DELETE_REVEAL_DELAY_MS = 1000
const DELETE_COUNTDOWN_MS = 5000
const DELETE_EXTRA_MS = 3000

type PendingDelete = {
  key: string
  ids: string[]
  label: string
  removeWorkDir: boolean
  force: boolean
  revealAt: number
  executeAt: number
}

const FilesDialog = lazy(() => import('./FilesDialog'))

const API_BASE = import.meta.env.VITE_API_BASE_URL ?? ''

const emptyForm: ScriptForm = {
  name: '',
  workDir: '',
  content: '',
  autoStart: false,
  restartPolicy: 'never',
}

function TerminalView({ scriptId }: { scriptId: string }) {
  const terminalRef = useRef<HTMLDivElement>(null)
  const xtermRef = useRef<Terminal | null>(null)
  const socketRef = useRef<WebSocket | null>(null)

  useEffect(() => {
    if (!terminalRef.current) return

    const term = new Terminal({
      cursorBlink: true,
      fontSize: 13,
      fontFamily: 'ui-monospace, SFMono-Regular, monospace',
      theme: {
        background: '#111827',
        foreground: '#e5e7eb',
      },
      convertEol: true,
    })

    const fitAddon = new FitAddon()
    term.loadAddon(fitAddon)
    term.open(terminalRef.current)
    
    // 立即执行一次 fit，然后延迟再执行一次以确保准确
    try {
      fitAddon.fit()
    } catch (e) {}
    
    setTimeout(() => {
      try {
        fitAddon.fit()
      } catch (e) {}
    }, 64)

    xtermRef.current = term

    const wsProtocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:'
    // 如果 API_BASE 是相对路径，需要补全主机名
    let wsBase = API_BASE
    if (!wsBase.startsWith('http')) {
      wsBase = window.location.host + API_BASE
    } else {
      wsBase = wsBase.replace(/^https?:\/\//, '')
    }
    
    const key = Cookies.get('minivisor_key')
    const wsUrl = `${wsProtocol}//${wsBase}/api/scripts/${scriptId}/terminal?key=${key}`
    
    const socket = new WebSocket(wsUrl)
    socketRef.current = socket

    socket.onopen = () => {
      // 连接成功后立即获取焦点
      term.focus()
      
      socket.send(JSON.stringify({
        type: 'resize',
        cols: term.cols,
        rows: term.rows
      }))
    }

    socket.onmessage = async (event) => {
      if (event.data instanceof Blob) {
        const text = await event.data.text()
        term.write(text)
      } else if (typeof event.data === 'string') {
        try {
          // 兼容旧的 JSON 格式（如果后端还在发送）
          const entry = JSON.parse(event.data) as LogEntry
          term.writeln(`\x1b[90m[${new Date(entry.timestamp).toLocaleTimeString()}]\x1b[0m ${entry.message}`)
        } catch (e) {
          term.write(event.data)
        }
      }
    }

    socket.onclose = () => {
      // 终端连接断开时不输出额外信息，保持纯净
    }

    term.onData((data) => {
      if (socket.readyState === WebSocket.OPEN) {
        socket.send(JSON.stringify({ type: 'input', data }))
      }
    })

    const handleResize = () => {
      fitAddon.fit()
      if (socket.readyState === WebSocket.OPEN) {
        socket.send(JSON.stringify({
          type: 'resize',
          cols: term.cols,
          rows: term.rows
        }))
      }
    }

    window.addEventListener('resize', handleResize)

    return () => {
      window.removeEventListener('resize', handleResize)
      socket.close()
      term.dispose()
    }
  }, [scriptId])

  return (
    <Box 
      ref={terminalRef} 
      sx={{ 
        height: 360, 
        width: '100%', 
        backgroundColor: '#111827', 
        borderRadius: 2, 
        overflow: 'hidden',
        '& .xterm-viewport': {
          backgroundColor: '#111827 !important'
        }
      }} 
    />
  )
}

function App() {
  const [config, setConfig] = useState<Config | null>(null)
  const [serviceStatus, setServiceStatus] = useState<ServiceStatus | null>(null)
  const [serviceDialogOpen, setServiceDialogOpen] = useState(false)
  const [filesOpen, setFilesOpen] = useState(false)
  const [migrationOpen, setMigrationOpen] = useState(false)
  const [migrationReceipt, setMigrationReceipt] = useState<ImportReceipt | null>(null)
  const [exportOpen, setExportOpen] = useState(false)
  const [exporting, setExporting] = useState(false)
  const [newDirectory, setNewDirectory] = useState(false)
  const [workArchive, setWorkArchive] = useState<File | null>(null)
  const [scripts, setScripts] = useState<Script[]>([])
  const [selectedId, setSelectedId] = useState<string | null>(null)
  const [form, setForm] = useState<ScriptForm>(emptyForm)
  const [loading, setLoading] = useState(true)
  const [saving, setSaving] = useState(false)
  const [actioning, setActioning] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('后端连接中...')
  const [bulkIds, setBulkIds] = useState<Set<string>>(new Set())
  const [pendingDeletes, setPendingDeletes] = useState<PendingDelete[]>([])
  const [now, setNow] = useState(() => Date.now())
  const [deleteReveal, setDeleteReveal] = useState(false)
  const [bulkDeleteReveal, setBulkDeleteReveal] = useState(false)
  const [deleteDirWarn, setDeleteDirWarn] = useState<{ ids: string[]; workDirs: string[] } | null>(
    null,
  )
  const [deleteRiskWarn, setDeleteRiskWarn] = useState<{
    pending: PendingDelete
    ids: string[]
    items: string[]
  } | null>(null)

  const [pairingOpen, setPairingOpen] = useState(!Cookies.get('minivisor_key'))
  const [pin, setPin] = useState('')
  const [pairingError, setPairingError] = useState('')

  const selectedScript = useMemo(
    () => scripts.find((script) => script.id === selectedId) ?? null,
    [scripts, selectedId],
  )

  const visiblePendingDeletes = useMemo(
    () => pendingDeletes.filter((item) => item.revealAt <= now),
    [pendingDeletes, now],
  )

  async function fetchJson<T>(path: string, init?: RequestInit): Promise<T> {
    const key = Cookies.get('minivisor_key')
    const headers = new Headers(init?.headers)
    if (!headers.has('Content-Type') && !(init?.body instanceof FormData)) {
      headers.set('Content-Type', 'application/json')
    }
    if (key) headers.set('X-Minivisor-Key', key)

    const response = await fetch(`${API_BASE}${path}`, { ...init, headers })

    const data = await response.json().catch(() => ({}))
    
    if (response.status === 401 && path !== '/api/pair' && path !== '/api/config') {
      Cookies.remove('minivisor_key')
      setPairingOpen(true)
      throw new Error('未授权，请重新配对')
    }

    if (!response.ok) {
      const error = new Error(data.error ?? '请求失败') as Error & { guard?: boolean }
      error.guard = data.guard === true
      throw error
    }

    return data as T
  }

  async function handlePair() {
    if (pin.length !== 4) {
      setPairingError('请输入4位 PIN 码')
      return
    }

    setActioning(true)
    setPairingError('')
    try {
      const data = await fetchJson<{ apiKey: string }>('/api/pair', {
        method: 'POST',
        body: JSON.stringify({ pin }),
      })
      // 设置永不过期的 Cookie (设置一个极长的过期时间，比如 100 年)
      Cookies.set('minivisor_key', data.apiKey, { expires: 365 * 100 })
      setPairingOpen(false)
      setPin('')
      // 重新加载数据
      loadConfig()
      loadServiceStatus()
      loadScripts()
    } catch (err) {
      setPairingError((err as Error).message)
    } finally {
      setActioning(false)
    }
  }

  async function loadScripts() {
    try {
      const data = await fetchJson<{ scripts: Script[] }>('/api/scripts')
      const scriptList = data?.scripts || []
      setScripts(scriptList)
      setNotice('后端已连接')

      setSelectedId((current) => {
        if (current && scriptList.some((script) => script.id === current)) {
          return current
        }
        return null
      })
    } catch (err) {
      console.error('Failed to load scripts:', err)
      setNotice('加载脚本失败')
    }
  }

  async function loadConfig() {
    try {
      const data = await fetchJson<Config>('/api/config')
      setConfig(data)
    } catch (err) {
      console.error('Failed to load config:', err)
    }
  }

  async function loadServiceStatus() {
    try {
      const data = await fetchJson<ServiceStatus>('/api/service/status')
      setServiceStatus(data)
    } catch (err) {
      console.error('Failed to load service status:', err)
    }
  }

  async function handleInstallService() {
    if (!serviceStatus?.type || serviceStatus.type === 'none') return
    
    setActioning(true)
    setError('')
    try {
      const data = await fetchJson<{ message: string }>('/api/service/install', {
        method: 'POST',
        body: JSON.stringify({ type: serviceStatus.type }),
      })
      alert(data.message)
      await loadServiceStatus()
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setActioning(false)
    }
  }

  useEffect(() => {
    loadConfig()
    loadServiceStatus()
    loadScripts()
      .catch((err: Error) => {
        setError(err.message)
        setNotice('后端连接失败')
      })
      .finally(() => setLoading(false))
  }, [])

  useEffect(() => {
    if (!selectedId) {
      setForm(emptyForm)
      return
    }

    const script = scripts.find((s) => s.id === selectedId)
    if (script) {
      setForm({
        name: script.name,
        workDir: script.workDir,
        content: script.content,
        autoStart: script.autoStart,
        restartPolicy: script.restartPolicy,
      })
    }
  }, [selectedId])

  useEffect(() => {
    const timer = window.setInterval(() => {
      loadScripts().catch(() => undefined)
    }, 3000)

    return () => window.clearInterval(timer)
  }, [])

  useEffect(() => {
    if (!selectedId) {
      return
    }
    loadScripts().catch(() => undefined)
  }, [selectedId])

  function updateForm<K extends keyof ScriptForm>(key: K, value: ScriptForm[K]) {
    setForm((current) => ({ ...current, [key]: value }))
  }

  async function selectImported(id: string) {
    await loadScripts()
    setSelectedId(id)
  }

  async function downloadExport(format: 'json' | 'zip') {
    if (!selectedScript) return
    setExporting(true)
    setError('')
    try {
      const url = `${API_BASE}/api/scripts/${selectedScript.id}/export?format=${format}`
      const response = await fetch(url, {
        headers: { 'X-Minivisor-Key': Cookies.get('minivisor_key') ?? '' },
      })
      if (response.status === 401) {
        Cookies.remove('minivisor_key')
        setPairingOpen(true)
      }
      if (!response.ok) {
        const data = await response.json().catch(() => ({}))
        throw new Error(data.error ?? '导出失败')
      }
      const objectUrl = URL.createObjectURL(await response.blob())
      const link = document.createElement('a')
      link.href = objectUrl
      link.download = `${selectedScript.name.replace(/[\\/]/g, '-')}.tinyvisor.${format}`
      link.click()
      window.setTimeout(() => URL.revokeObjectURL(objectUrl), 1000)
      setExportOpen(false)
    } catch (err) {
      setError((err as Error).message)
      setExportOpen(false)
    } finally {
      setExporting(false)
    }
  }

  async function handleSave() {
    setSaving(true)
    setError('')

    try {
      if (selectedScript) {
        await fetchJson<{ script: Script }>(`/api/scripts/${selectedScript.id}`, {
          method: 'PUT',
          body: JSON.stringify(form),
        })
      } else if (newDirectory || workArchive) {
        const id = Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) => byte.toString(16).padStart(2, '0')).join('')
        const manifest = {
          version: 1, importId: id, instance: form,
          directory: newDirectory ? 'createNew' : 'useExisting',
          ...(workArchive ? { archive: { file: 'workdir.zip' } } : {}),
        }
        const body = new FormData()
        body.append('manifest', new Blob([JSON.stringify(manifest)], { type: 'application/json' }), 'instance.json')
        if (workArchive) body.append('archive', workArchive, 'workdir.zip')
        const data = await fetchJson<ImportReceipt>('/api/imports', { method: 'POST', body })
        setMigrationReceipt(data)
        setMigrationOpen(true)
        if (data.status === 'imported' && data.scriptId) {
          setWorkArchive(null)
          setNewDirectory(false)
          await selectImported(data.scriptId)
        }
      } else {
        const data = await fetchJson<{ script: Script }>('/api/scripts', {
          method: 'POST',
          body: JSON.stringify(form),
        })
        setSelectedId(data.script.id)
      }

      await loadScripts()
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setSaving(false)
    }
  }

  async function handleStart() {
    if (!selectedScript) {
      return
    }

    setActioning(true)
    setError('')
    try {
      await fetchJson(`/api/scripts/${selectedScript.id}/start`, { method: 'POST' })
      await loadScripts()
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setActioning(false)
    }
  }

  async function handleStop() {
    if (!selectedScript) {
      return
    }

    setActioning(true)
    setError('')
    try {
      await fetchJson(`/api/scripts/${selectedScript.id}/stop`, { method: 'POST' })
      await loadScripts()
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setActioning(false)
    }
  }

  async function handleKill() {
    if (!selectedScript) {
      return
    }

    setActioning(true)
    setError('')
    try {
      await fetchJson(`/api/scripts/${selectedScript.id}/kill`, { method: 'POST' })
      await loadScripts()
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setActioning(false)
    }
  }

  function handleDelete() {
    if (!selectedScript) {
      return
    }
    if (!deleteReveal) {
      setDeleteReveal(true)
      return
    }
    setDeleteReveal(false)
    scheduleDelete([selectedScript.id], false)
  }

  function handleCreateNew() {
    setSelectedId(null)
    setForm(emptyForm)
    setError('')
  }

  function toggleBulk(id: string) {
    setBulkIds((prev) => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }

  function toggleBulkAll() {
    if (bulkIds.size === scripts.length) {
      setBulkIds(new Set())
    } else {
      setBulkIds(new Set(scripts.map((s) => s.id)))
    }
  }

  function scheduleDelete(ids: string[], removeWorkDir: boolean, force = false) {
    if (ids.length === 0) return
    setError('')
    const start = Date.now()
    const revealAt = start + DELETE_REVEAL_DELAY_MS
    setPendingDeletes((prev) => [
      ...prev,
      {
        key: `${start}-${Math.random()}`,
        ids,
        label: ids.map((id) => scripts.find((s) => s.id === id)?.name ?? id).join('、'),
        removeWorkDir,
        force,
        revealAt,
        executeAt: revealAt + DELETE_COUNTDOWN_MS + DELETE_EXTRA_MS,
      },
    ])
  }

  function undoDelete(key: string) {
    setPendingDeletes((prev) => prev.filter((item) => item.key !== key))
  }

  function askDeleteWorkDir(ids: string[]) {
    if (ids.length === 0) return
    setError('')
    setDeleteReveal(false)
    setBulkDeleteReveal(false)
    const workDirs = Array.from(
      new Set(ids.map((id) => scripts.find((s) => s.id === id)?.workDir ?? '')),
    ).filter(Boolean)
    setDeleteDirWarn({ ids, workDirs })
  }

  async function executeDelete(pending: PendingDelete) {
    const { ids, removeWorkDir, force } = pending
    setActioning(true)
    setError('')
    const failed: string[] = []
    const kept: string[] = []
    const guarded: { id: string; label: string }[] = []
    for (const id of ids) {
      const script = scripts.find((s) => s.id === id)
      const name = script?.name ?? id
      try {
        const data = await fetchJson<{ workDirKept?: boolean }>(
          `/api/scripts/${id}?deleteWorkDir=${removeWorkDir}&force=${force}`,
          { method: 'DELETE' },
        )
        if (data.workDirKept) {
          kept.push(name)
        }
      } catch (err) {
        const error = err as Error & { guard?: boolean }
        if (error.guard) {
          guarded.push({ id, label: `${name}：${script?.workDir ?? ''}（${error.message}）` })
        } else {
          failed.push(`${name}: ${error.message}`)
        }
      }
    }

    setBulkIds(new Set())
    if (ids.includes(selectedId ?? '')) {
      setSelectedId(null)
    }
    await loadScripts()
    setActioning(false)

    if (guarded.length > 0) {
      setDeleteRiskWarn({
        pending,
        ids: guarded.map((item) => item.id),
        items: guarded.map((item) => item.label),
      })
    }

    const messages: string[] = []
    if (kept.length > 0) {
      messages.push(`运行目录仍被其他脚本使用，未删除：${kept.join('、')}`)
    }
    if (failed.length > 0) {
      messages.push(`其中 ${failed.length} 个失败：\n${failed.join('\n')}`)
    }
    if (messages.length > 0) {
      setError(messages.join('\n'))
    }
  }

  useEffect(() => {
    if (pendingDeletes.length === 0) return
    const timer = setInterval(() => setNow(Date.now()), 500)
    return () => clearInterval(timer)
  }, [pendingDeletes.length])

  useEffect(() => {
    const due = pendingDeletes.filter((item) => item.executeAt <= now)
    if (due.length === 0) return
    setPendingDeletes((prev) => prev.filter((item) => item.executeAt > now))
    due.forEach((item) => {
      void executeDelete(item)
    })
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [now, pendingDeletes])

  async function runBulk(action: 'start' | 'stop' | 'kill' | 'delete') {
    const ids = Array.from(bulkIds)
    if (ids.length === 0) return
    if (action === 'delete') {
      if (!bulkDeleteReveal) {
        setBulkDeleteReveal(true)
        return
      }
      setBulkDeleteReveal(false)
      scheduleDelete(ids, false)
      return
    }

    setActioning(true)
    setError('')
    const failed: string[] = []
    for (const id of ids) {
      try {
        await fetchJson(`/api/scripts/${id}/${action}`, { method: 'POST' })
      } catch (err) {
        failed.push(`${id}: ${(err as Error).message}`)
      }
    }
    setBulkIds(new Set())
    await loadScripts()
    setActioning(false)
    if (failed.length > 0) {
      setError(`其中 ${failed.length} 个失败：\n${failed.join('\n')}`)
    }
  }

  return (
    <Box sx={{ minHeight: '100vh', backgroundColor: '#f5f7fb' }}>
      <AppBar position="static">
        <Toolbar>
          <Typography variant="h6" sx={{ flexGrow: 1 }}>
            {config?.name ?? 'Tinyvisor'}
          </Typography>
          <Button color="inherit" onClick={() => setFilesOpen(true)}>文件</Button>
          <Button
            color="inherit"
            onClick={() => {
              loadServiceStatus()
              setServiceDialogOpen(true)
            }}
            sx={{ mr: 2 }}
          >
            服务管理
          </Button>
          <Chip
            label={notice}
            color={notice.includes('失败') ? 'error' : 'success'}
            variant="outlined"
            sx={{ color: 'white', borderColor: 'rgba(255,255,255,0.4)' }}
          />
        </Toolbar>
      </AppBar>

      <Container maxWidth={false} sx={{ py: 3 }}>
        <Stack
          direction={{ xs: 'column', lg: 'row' }}
          spacing={3}
          sx={{ alignItems: 'stretch' }}
        >
          <Paper elevation={2} sx={{ width: { xs: '100%', lg: 320 }, p: 2 }}>
            <Stack spacing={2}>
              <Stack
                direction="row"
                sx={{ justifyContent: 'space-between', alignItems: 'center' }}
              >
                <Typography variant="h6">脚本列表</Typography>
                <Stack direction="row" spacing={1}>
                  <Button size="small" onClick={() => { setMigrationReceipt(null); setMigrationOpen(true) }}>导入实例</Button>
                  <Button variant="contained" size="small" onClick={handleCreateNew}>新建脚本</Button>
                </Stack>
              </Stack>

              {scripts.length > 0 && (
                <Stack spacing={1}>
                  <Stack direction="row" sx={{ alignItems: 'center' }}>
                    <Checkbox
                      size="small"
                      checked={scripts.length > 0 && bulkIds.size === scripts.length}
                      indeterminate={bulkIds.size > 0 && bulkIds.size < scripts.length}
                      onChange={toggleBulkAll}
                    />
                    <Typography variant="caption" color="text.secondary">
                      {bulkIds.size === 0
                        ? '全选'
                        : `已选 ${bulkIds.size} / ${scripts.length}`}
                    </Typography>
                  </Stack>

                  {bulkIds.size > 0 && (
                    <Stack direction="row" spacing={1} sx={{ flexWrap: 'wrap' }}>
                      <Tooltip title="批量启动">
                        <Button
                          size="small"
                          variant="outlined"
                          disabled={actioning}
                          onClick={() => runBulk('start')}
                        >
                          启动
                        </Button>
                      </Tooltip>
                      <Tooltip title="批量优雅停止">
                        <Button
                          size="small"
                          variant="outlined"
                          color="warning"
                          disabled={actioning}
                          onClick={() => runBulk('stop')}
                        >
                          停止
                        </Button>
                      </Tooltip>
                      <Tooltip title="批量 Kill">
                        <Button
                          size="small"
                          variant="outlined"
                          color="error"
                          disabled={actioning}
                          onClick={() => runBulk('kill')}
                        >
                          Kill
                        </Button>
                      </Tooltip>
                      <Box sx={{ display: 'flex', gap: 1 }}>
                        <Tooltip title="批量停止并删除">
                          <Button
                            size="small"
                            variant="outlined"
                            color="inherit"
                            disabled={actioning}
                            onClick={() => runBulk('delete')}
                          >
                            删除
                          </Button>
                        </Tooltip>
                        <Tooltip title="批量彻底删除（连同运行目录）">
                          <Button
                            className="tv-thorough"
                            size="small"
                            variant="outlined"
                            color="error"
                            sx={{ display: bulkDeleteReveal ? 'inline-flex' : 'none' }}
                            disabled={actioning}
                            onClick={() => askDeleteWorkDir(Array.from(bulkIds))}
                          >
                            彻底删除
                          </Button>
                        </Tooltip>
                      </Box>
                    </Stack>
                  )}
                </Stack>
              )}

              {loading ? (
                <Box sx={{ py: 6, textAlign: 'center' }}>
                  <CircularProgress size={28} />
                </Box>
              ) : (
                <List disablePadding sx={{ border: '1px solid #e0e4ea', borderRadius: 2 }}>
                  {scripts.length === 0 ? (
                    <Box sx={{ p: 2 }}>
                      <Typography color="text.secondary">还没有脚本，先创建一个。</Typography>
                    </Box>
                  ) : (
                    scripts.map((script, index) => (
                      <Box key={script.id}>
                        <ListItemButton
                          selected={script.id === selectedId}
                          onClick={() => setSelectedId(script.id)}
                          alignItems="flex-start"
                          sx={{ pr: 1 }}
                        >
                          <Checkbox
                            size="small"
                            checked={bulkIds.has(script.id)}
                            onClick={(e) => {
                              e.stopPropagation()
                            }}
                            onChange={() => toggleBulk(script.id)}
                            sx={{ ml: -1, mr: 0.5 }}
                          />
                          <ListItemText
                            primary={script.name}
                            secondary={
                              <Stack spacing={0.5} sx={{ mt: 0.5 }}>
                                <Box>
                                  <Chip
                                    size="small"
                                    label={script.status === 'running' ? '运行中' : '已停止'}
                                    color={script.status === 'running' ? 'success' : 'default'}
                                  />
                                </Box>
                                <Typography variant="caption" color="text.secondary">
                                  {script.workDir}
                                </Typography>
                                <Typography variant="caption" color="text.secondary">
                                  {script.autoStart ? '服务启动时自动运行' : '手动启动'}
                                </Typography>
                                <Typography variant="caption" color="text.secondary">
                                  重启策略：{
                                    script.restartPolicy === 'never' ? '从不' :
                                    script.restartPolicy === 'always' ? '总是' :
                                    script.restartPolicy === 'unless-stopped' ? '除非手动停止' :
                                    script.restartPolicy === 'on-failure' ? '失败时' : script.restartPolicy
                                  }
                                </Typography>
                              </Stack>
                            }
                          />
                        </ListItemButton>
                        {index < scripts.length - 1 && <Divider />}
                      </Box>
                    ))
                  )}
                </List>
              )}
            </Stack>
          </Paper>

          <Stack spacing={3} sx={{ flex: 1 }}>
            {error ? <Alert severity="error">{error}</Alert> : null}

            <Paper elevation={2} sx={{ p: 3 }}>
              <Stack spacing={2}>
                <Box>
                  <Typography variant="h6">
                    {selectedScript ? `编辑脚本：${selectedScript.name}` : '创建脚本'}
                  </Typography>
                  <Typography variant="body2" color="text.secondary" sx={{ mt: 0.5 }}>
                    当前按 Shell 脚本方式执行，脚本会使用 bash 在指定目录中运行。
                  </Typography>
                  {selectedScript?.status === 'running' ? (
                    <Typography variant="body2" color="warning.main" sx={{ mt: 0.5 }}>
                      脚本正在运行，当前保存的修改会在下次启动时生效。
                    </Typography>
                  ) : null}
                </Box>

                <TextField
                  label="脚本名称"
                  value={form.name}
                  onChange={(event) => updateForm('name', event.target.value)}
                  fullWidth
                />

                <TextField
                  label="运行目录"
                  value={form.workDir}
                  onChange={(event) => updateForm('workDir', event.target.value)}
                  fullWidth
                  placeholder="/home/lnb/project"
                />

                {!selectedScript && (
                  <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1} sx={{ alignItems: 'start' }}>
                    <FormControlLabel
                      control={<Checkbox checked={newDirectory} onChange={(_, value) => setNewDirectory(value)} />}
                      label="创建运行目录"
                    />
                    <Button component="label">
                      {workArchive ? workArchive.name : '选择工作目录 ZIP'}
                      <input type="file" hidden accept=".zip" onChange={(event) => {
                        setWorkArchive(event.target.files?.[0] ?? null)
                        event.target.value = ''
                      }} />
                    </Button>
                    {workArchive && <Button onClick={() => setWorkArchive(null)}>移除 ZIP</Button>}
                  </Stack>
                )}

                <TextField
                  label="脚本内容"
                  value={form.content}
                  onChange={(event) => updateForm('content', event.target.value)}
                  fullWidth
                  multiline
                  minRows={12}
                  placeholder={'echo "hello"\npwd\nls -la'}
                />

                <FormControl fullWidth>
                  <InputLabel id="restart-policy-label">重启策略</InputLabel>
                  <Select
                    labelId="restart-policy-label"
                    value={form.restartPolicy}
                    label="重启策略"
                    onChange={(event) => updateForm('restartPolicy', event.target.value as RestartPolicy)}
                  >
                    <MenuItem value="never">从不重启 (never)</MenuItem>
                    <MenuItem value="always">总是重启 (always)</MenuItem>
                    <MenuItem value="unless-stopped">除非手动停止 (unless-stopped)</MenuItem>
                    <MenuItem value="on-failure">失败时重启 (on-failure)</MenuItem>
                  </Select>
                </FormControl>

                <FormControlLabel
                  control={
                    <Switch
                      checked={form.autoStart}
                      onChange={(event) => updateForm('autoStart', event.target.checked)}
                    />
                  }
                  label="随服务启动自动运行"
                />

                <Stack direction={{ xs: 'column', sm: 'row' }} spacing={1.5}>
                  <Button variant="contained" onClick={handleSave} disabled={saving}>
                    {saving ? '保存中...' : selectedScript ? '保存修改' : '创建脚本'}
                  </Button>
                  {selectedScript && <Button onClick={() => setExportOpen(true)}>导出实例</Button>}
                  <Button
                    variant="outlined"
                    onClick={handleStart}
                    disabled={!selectedScript || actioning || selectedScript.status === 'running'}
                  >
                    启动
                  </Button>
                  <Button
                    variant="outlined"
                    color="warning"
                    onClick={handleStop}
                    disabled={!selectedScript || actioning || selectedScript.status !== 'running'}
                  >
                    优雅停止
                  </Button>
                  <Button
                    variant="outlined"
                    color="error"
                    onClick={handleKill}
                    disabled={!selectedScript || actioning || selectedScript.status !== 'running'}
                  >
                    Kill
                  </Button>
                  <Box sx={{ display: 'flex', gap: 1 }}>
                    <Button
                      variant="outlined"
                      color="inherit"
                      onClick={handleDelete}
                      disabled={!selectedScript || actioning}
                    >
                      停止并删除
                    </Button>
                    <Button
                      variant="outlined"
                      color="error"
                      sx={{ display: deleteReveal ? 'inline-flex' : 'none' }}
                      onClick={() => selectedScript && askDeleteWorkDir([selectedScript.id])}
                      disabled={!selectedScript || actioning}
                    >
                      彻底删除
                    </Button>
                  </Box>
                  <Button variant="outlined" onClick={() => setFilesOpen(true)}>
                    文件管理
                  </Button>
                </Stack>

                {selectedScript ? (
                  <Stack direction={{ xs: 'column', md: 'row' }} spacing={1.5}>
                    <Chip
                      label={selectedScript.status === 'running' ? '状态：运行中' : '状态：已停止'}
                      color={selectedScript.status === 'running' ? 'success' : 'default'}
                    />
                    {selectedScript.pid ? <Chip label={`PID: ${selectedScript.pid}`} /> : null}
                    <Chip
                      label={
                        selectedScript.autoStart ? '启动策略：自动运行' : '启动策略：手动运行'
                      }
                    />
                    <Chip
                      label={`重启策略：${
                        selectedScript.restartPolicy === 'never' ? '从不' :
                        selectedScript.restartPolicy === 'always' ? '总是' :
                        selectedScript.restartPolicy === 'unless-stopped' ? '除非手动停止' :
                        selectedScript.restartPolicy === 'on-failure' ? '失败时' : selectedScript.restartPolicy
                      }`}
                    />
                  </Stack>
                ) : null}
              </Stack>
            </Paper>

            <Paper elevation={2} sx={{ p: 3 }}>
              <Stack spacing={2}>
                <Box>
                  <Typography variant="h6">实时日志</Typography>
                  <Typography variant="body2" color="text.secondary" sx={{ mt: 0.5 }}>
                    这里会显示脚本的 stdout、stderr 和系统事件。支持 ANSI 颜色及键盘交互。
                  </Typography>
                </Box>

                {selectedId ? (
                  <TerminalView scriptId={selectedId} />
                ) : (
                  <Box
                    sx={{
                      height: 360,
                      borderRadius: 2,
                      backgroundColor: '#111827',
                      color: '#9ca3af',
                      display: 'flex',
                      alignItems: 'center',
                      justifyContent: 'center',
                      fontFamily: 'ui-monospace, SFMono-Regular, monospace',
                      fontSize: 13,
                    }}
                  >
                    选择一个脚本后可查看日志。
                  </Box>
                )}
              </Stack>
            </Paper>

            <Paper elevation={2} sx={{ p: 3 }}>
              <Stack spacing={2}>
                <Box>
                  <Typography variant="h6">文件管理</Typography>
                  <Typography variant="body2" color="text.secondary" sx={{ mt: 0.5 }}>
                    展开服务器目录中的文件，点击文件即可查看或编辑。
                    {selectedScript ? `当前脚本运行目录：${selectedScript.workDir}` : ''}
                  </Typography>
                </Box>

                <Suspense fallback={<CircularProgress aria-label="正在加载文件浏览器" />}>
                  <FilesDialog key={pairingOpen ? 'unpaired' : 'paired'} inline fetchJson={fetchJson} />
                </Suspense>
              </Stack>
            </Paper>
          </Stack>
        </Stack>
      </Container>

      {migrationOpen && <MigrationDialog
        initial={migrationReceipt}
        onClose={() => setMigrationOpen(false)}
        onImported={(id) => { setWorkArchive(null); setNewDirectory(false); void selectImported(id) }}
        fetchJson={fetchJson}
      />}

      <Dialog open={exportOpen} onClose={exporting ? undefined : () => setExportOpen(false)}>
        <DialogTitle>导出实例</DialogTitle>
        <DialogContent>
          <Stack spacing={1}>
            <Button disabled={exporting} onClick={() => void downloadExport('json')}>仅导出静态文件</Button>
            <Button disabled={exporting} onClick={() => void downloadExport('zip')}>导出静态文件和完整工作目录</Button>
          </Stack>
        </DialogContent>
        <DialogActions>
          <Button disabled={exporting} onClick={() => setExportOpen(false)}>{exporting ? '正在准备导出…' : '取消'}</Button>
        </DialogActions>
      </Dialog>

      {filesOpen && (
        <Suspense fallback={<CircularProgress aria-label="正在加载文件浏览器" />}>
          <FilesDialog fetchJson={fetchJson} onClose={() => setFilesOpen(false)} />
        </Suspense>
      )}

      <Dialog
        open={serviceDialogOpen}
        onClose={() => setServiceDialogOpen(false)}
        maxWidth="sm"
        fullWidth
      >
        <DialogTitle>服务管理 (systemd / OpenRC)</DialogTitle>
        <DialogContent>
          <Stack spacing={2} sx={{ mt: 1 }}>
            <Box>
              <Typography variant="subtitle2" gutterBottom>
                当前系统环境
              </Typography>
              <Typography variant="body2" color="text.secondary">
                检测到的初始化系统：
                <Box component="span" sx={{ fontWeight: 'bold', ml: 1, color: 'primary.main' }}>
                  {serviceStatus?.type === 'none' ? '未检测到' : serviceStatus?.type}
                </Box>
              </Typography>
            </Box>

            <Divider />

            <Box>
              <Typography variant="subtitle2" gutterBottom>
                安装状态
              </Typography>
              {serviceStatus?.installed ? (
                <Alert severity="success" sx={{ py: 0 }}>
                  服务已安装在：{serviceStatus.unitPath}
                </Alert>
              ) : (
                <Alert severity="info" sx={{ py: 0 }}>
                  服务尚未安装为系统自启动服务。
                </Alert>
              )}
            </Box>

            <Box>
              <Typography variant="subtitle2" gutterBottom>
                专用用户检查
              </Typography>
              {serviceStatus?.userExists ? (
                <Typography variant="body2" color="success.main">
                  ✓ 用户 'tinyvisor' 已存在。
                </Typography>
              ) : (
                <Typography variant="body2" color="warning.main">
                  ⚠ 用户 'tinyvisor' 不存在。安装前请手动创建：
                  <Box
                    component="pre"
                    sx={{
                      p: 1,
                      backgroundColor: '#f0f0f0',
                      borderRadius: 1,
                      fontSize: 12,
                      mt: 1,
                    }}
                  >
                    sudo useradd -r -s /bin/false tinyvisor
                  </Box>
                </Typography>
              )}
            </Box>

            {!serviceStatus?.installed && serviceStatus?.canInstall && (
              <Box>
                <Typography variant="subtitle2" gutterBottom>
                  操作建议
                </Typography>
                <Typography variant="body2">
                  点击下方按钮生成配置文件。由于需要写入系统目录，如果当前进程权限不足，后端会提示你使用
                  sudo 命令在终端完成。
                </Typography>
              </Box>
            )}
          </Stack>
        </DialogContent>
        <DialogActions>
          <Button onClick={() => setServiceDialogOpen(false)}>关闭</Button>
          {!serviceStatus?.installed && serviceStatus?.canInstall && (
            <Button
              variant="contained"
              onClick={handleInstallService}
              disabled={actioning}
            >
              生成配置并安装
            </Button>
          )}
        </DialogActions>
      </Dialog>

      <Dialog
        open={pairingOpen}
        maxWidth="xs"
        fullWidth
      >
        <DialogTitle>设备配对</DialogTitle>
        <DialogContent>
          <DialogContentText sx={{ mb: 2 }}>
            首次使用或密钥失效，请在服务器本地生成配对码后输入。终端界面按 G 可生成新配对码（10分钟有效）。
          </DialogContentText>
          {pairingError && (
            <Alert severity="error" sx={{ mb: 2 }}>
              {pairingError}
            </Alert>
          )}
          <TextField
            autoFocus
            label="4 位 PIN 码"
            value={pin}
            onChange={(e) => setPin(e.target.value.slice(0, 4))}
            fullWidth
            variant="outlined"
            slotProps={{
              htmlInput: {
                style: { textAlign: 'center', fontSize: 24, letterSpacing: 8 }
              }
            }}
            onKeyDown={(e) => {
              if (e.key === 'Enter') {
                handlePair()
              }
            }}
          />
        </DialogContent>
        <DialogActions sx={{ px: 3, pb: 3 }}>
          <Button
            fullWidth
            variant="contained"
            onClick={handlePair}
            disabled={actioning || pin.length !== 4}
          >
            {actioning ? '配对中...' : '开始配对'}
          </Button>
        </DialogActions>
      </Dialog>

      <Dialog
        open={Boolean(deleteDirWarn)}
        onClose={() => setDeleteDirWarn(null)}
        maxWidth="sm"
        fullWidth
      >
        <DialogTitle>彻底删除</DialogTitle>
        <DialogContent>
          <Alert severity="warning" sx={{ mb: 2 }}>
            以下运行目录及其中的所有文件将被永久删除，无法恢复。
          </Alert>
          <List dense>
            {deleteDirWarn?.workDirs.map((dir) => (
              <ListItemText
                key={dir}
                primary={dir}
                slotProps={{ primary: { sx: { fontFamily: 'ui-monospace, monospace', fontSize: 13 } } }}
              />
            ))}
          </List>
        </DialogContent>
        <DialogActions sx={{ px: 3, pb: 3 }}>
          <Button onClick={() => setDeleteDirWarn(null)}>取消</Button>
          <Button
            variant="contained"
            color="error"
            onClick={() => {
              const ids = deleteDirWarn?.ids ?? []
              setDeleteDirWarn(null)
              scheduleDelete(ids, true)
            }}
          >
            彻底删除
          </Button>
        </DialogActions>
      </Dialog>

      <Dialog
        open={Boolean(deleteRiskWarn)}
        onClose={() => setDeleteRiskWarn(null)}
        maxWidth="sm"
        fullWidth
      >
        <DialogTitle>高风险删除</DialogTitle>
        <DialogContent>
          <Alert severity="error" sx={{ mb: 2 }}>
            以下运行目录的删除范围超出该脚本自身，可能影响系统或 Tinyvisor 本身。
          </Alert>
          <List dense>
            {deleteRiskWarn?.items.map((item) => (
              <ListItemText
                key={item}
                primary={item}
                slotProps={{ primary: { sx: { fontFamily: 'ui-monospace, monospace', fontSize: 13 } } }}
              />
            ))}
          </List>
        </DialogContent>
        <DialogActions sx={{ px: 3, pb: 3 }}>
          <Button onClick={() => setDeleteRiskWarn(null)}>取消</Button>
          <Button
            variant="contained"
            color="error"
            onClick={() => {
              const warn = deleteRiskWarn
              setDeleteRiskWarn(null)
              if (warn) {
                void executeDelete({ ...warn.pending, ids: warn.ids, force: true })
              }
            }}
          >
            仍然删除
          </Button>
        </DialogActions>
      </Dialog>

      {visiblePendingDeletes.length > 0 && (
        <Stack
          spacing={1}
          sx={{
            position: 'fixed',
            left: 0,
            right: 0,
            bottom: 16,
            alignItems: 'center',
            zIndex: 1400,
            pointerEvents: 'none',
          }}
        >
          {visiblePendingDeletes.map((item) => {
            const countdown = Math.max(
              0,
              Math.ceil((item.executeAt - now - DELETE_EXTRA_MS) / DELETE_COUNTDOWN_MS) *
                (DELETE_COUNTDOWN_MS / 1000),
            )
            return (
              <Alert
                key={item.key}
                severity="warning"
                sx={{ pointerEvents: 'auto', maxWidth: '90vw' }}
                action={
                  <Button color="inherit" size="small" onClick={() => undoDelete(item.key)}>
                    撤销
                  </Button>
                }
              >
                {item.removeWorkDir ? '彻底删除' : '删除'}：{item.label}{' '}
                {countdown > 0 ? `将在 ${countdown} 秒后执行` : '即将执行'}
              </Alert>
            )
          })}
        </Stack>
      )}
    </Box>
  )
}

export default App
