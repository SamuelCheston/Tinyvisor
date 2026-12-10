import { useState } from 'react'
import {
  Alert, Button, Checkbox, Dialog, DialogActions, DialogContent, DialogTitle,
  FormControlLabel, MenuItem, Stack, TextField, Typography,
} from '@mui/material'

export type ImportReceipt = {
  importId: string
  status: 'queued' | 'pending' | 'failed' | 'imported' | 'skipped'
  name?: string
  workDir?: string
  directory?: string
  scriptId?: string
  revision?: string
  error?: string
  conflicts?: { kind: string; path?: string; detail?: string }[]
}

type Props = {
  initial: ImportReceipt | null
  onClose: () => void
  onImported: (id: string) => void
  fetchJson: <T>(path: string, init?: RequestInit) => Promise<T>
}

const conflictLabels: Record<string, string> = {
  instance: '已有同名实例',
  file: '目标条目与压缩包不同',
  shared_directory: '工作目录与其他实例重叠',
  directory_missing: '找不到指定目录',
  directory_type: '目标路径不是文件夹',
  directory_exists: '目标文件夹已存在',
  directory_unavailable: '无法在目标路径创建目录',
}

function ResolveImport({ receipt, busy, resolve }: {
  receipt: ImportReceipt
  busy: boolean
  resolve: (decision: Record<string, unknown>) => void
}) {
  const [name, setName] = useState(receipt.name ?? '')
  const [workDir, setWorkDir] = useState(receipt.workDir ?? '')
  const [directory, setDirectory] = useState(receipt.directory ?? 'useExisting')
  const [replace, setReplace] = useState(false)
  const [useSharedDirectory, setUseSharedDirectory] = useState(false)
  const [files, setFiles] = useState<Record<string, string>>({})
  const conflicts = receipt.conflicts ?? []

  return <Stack spacing={2}>
    <TextField label="实例名称" value={name} onChange={(event) => setName(event.target.value)} />
    <TextField label="目标工作目录" value={workDir} onChange={(event) => setWorkDir(event.target.value)} />
    <TextField select label="目录方式" value={directory} onChange={(event) => setDirectory(event.target.value)}>
      <MenuItem value="useExisting">使用已有文件夹</MenuItem>
      <MenuItem value="createNew">创建新文件夹</MenuItem>
    </TextField>
    {conflicts.map((conflict) => (
      <Stack key={`${conflict.kind}:${conflict.path}:${conflict.detail}`} spacing={1}>
        <Typography variant="body2" sx={{ overflowWrap: 'anywhere' }}>
          {conflictLabels[conflict.kind] ?? conflict.kind} · {conflict.path} {conflict.detail}
        </Typography>
        {conflict.kind === 'file' && conflict.path ? (
          <TextField
            select size="small" label={`处理 ${conflict.path}`}
            value={files[conflict.path] ?? ''}
            onChange={(event) => setFiles({ ...files, [conflict.path!]: event.target.value })}
          >
            <MenuItem value="keep">保留目标文件</MenuItem>
            <MenuItem value="overwrite">使用压缩包中的文件</MenuItem>
          </TextField>
        ) : null}
      </Stack>
    ))}
    {conflicts.some((conflict) => conflict.kind === 'instance') && (
      <FormControlLabel control={<Checkbox checked={replace} onChange={(_, value) => setReplace(value)} />} label="确认替换同名实例定义" />
    )}
    {conflicts.some((conflict) => conflict.kind === 'shared_directory') && (
      <FormControlLabel control={<Checkbox checked={useSharedDirectory} onChange={(_, value) => setUseSharedDirectory(value)} />} label="确认写入重叠的工作目录" />
    )}
    <Stack direction="row" spacing={1}>
      <Button onClick={() => resolve({ skip: true })} disabled={busy}>跳过导入</Button>
      <Button variant="contained" disabled={busy || !name.trim() || !workDir.trim()}
        onClick={() => resolve({ name, workDir, directory, replace, useSharedDirectory, files })}>继续导入</Button>
    </Stack>
  </Stack>
}

export default function MigrationDialog({ initial, onClose, onImported, fetchJson }: Props) {
  const [receipt, setReceipt] = useState(initial)
  const [pending, setPending] = useState<ImportReceipt[]>([])
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  async function run(action: () => Promise<void>) {
    setBusy(true)
    setError('')
    try {
      await action()
    } catch (err) {
      setError((err as Error).message)
    } finally {
      setBusy(false)
    }
  }

  function receive(result: ImportReceipt) {
    setReceipt(result)
    if (result.status === 'imported' && result.scriptId) onImported(result.scriptId)
  }

  function upload(file: File) {
    const params = new FormData()
    const json = file.name.toLowerCase().endsWith('.json')
    if (json) params.append('manifest', file)
    const request = json
      ? { method: 'POST', body: params }
      : { method: 'POST', body: file, headers: { 'Content-Type': 'application/zip' } }
    void run(async () => receive(await fetchJson<ImportReceipt>('/api/imports', request)))
  }

  function loadPending() {
    void run(async () => {
      const result = await fetchJson<{ imports: ImportReceipt[] }>('/api/imports')
      setPending(result.imports.filter((item) => item.status === 'pending'))
    })
  }

  function resolve(decision: Record<string, unknown>) {
    if (!receipt) return
    void run(async () => {
      const result = await fetchJson<ImportReceipt>(`/api/imports/${receipt.importId}/decision`, {
        method: 'POST',
        body: JSON.stringify({ ...decision, revision: receipt.revision }),
      })
      receive(result)
    })
  }

  return <Dialog open onClose={busy ? undefined : onClose} maxWidth="sm" fullWidth>
    <DialogTitle>导入实例</DialogTitle>
    <DialogContent>
      <Stack spacing={2} sx={{ pt: 1 }}>
        <Stack direction="row" spacing={1}>
          <Button variant="outlined" component="label" disabled={busy}>
            选择 JSON 或 ZIP
            <input type="file" hidden accept=".json,.zip" onChange={(event) => {
              const file = event.target.files?.[0]
              if (file) upload(file)
              event.target.value = ''
            }} />
          </Button>
          <Button disabled={busy} onClick={loadPending}>查看待确认导入</Button>
        </Stack>
        {busy && <Typography role="status">正在处理导入…</Typography>}
        {error && <Alert severity="error">{error}</Alert>}
        {pending.filter((item) => item.importId !== receipt?.importId).map((item) => (
          <Button key={item.importId} disabled={busy} onClick={() => setReceipt(item)} sx={{ alignSelf: 'start' }}>
            {item.name} · {item.workDir}
          </Button>
        ))}
        {receipt?.status === 'imported' && <Alert severity="success">已导入 {receipt.name} · {receipt.workDir}</Alert>}
        {receipt?.status === 'failed' && <Alert severity="error">{receipt.error}</Alert>}
        {receipt?.status === 'skipped' && <Alert severity="info">已跳过 {receipt.name}</Alert>}
        {receipt?.status === 'pending' && <ResolveImport
          key={`${receipt.importId}:${receipt.revision}`} receipt={receipt} busy={busy} resolve={resolve}
        />}
      </Stack>
    </DialogContent>
    <DialogActions><Button disabled={busy} onClick={onClose}>关闭</Button></DialogActions>
  </Dialog>
}
