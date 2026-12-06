import { useEffect, useEffectEvent, useRef, useState } from 'react'
import { Alert, Box, Button, CircularProgress, Dialog, DialogActions, DialogContent, DialogTitle, Stack, Typography } from '@mui/material'
import DescriptionOutlined from '@mui/icons-material/DescriptionOutlined'
import FolderOutlined from '@mui/icons-material/FolderOutlined'
import { SimpleTreeView } from '@mui/x-tree-view/SimpleTreeView'
import { TreeItem } from '@mui/x-tree-view/TreeItem'
import CodeMirror, { type ViewUpdate } from '@uiw/react-codemirror'
import { json } from '@codemirror/lang-json'
import { markdown } from '@codemirror/lang-markdown'
import { yaml } from '@codemirror/lang-yaml'
import { StreamLanguage } from '@codemirror/language'
import { shell } from '@codemirror/legacy-modes/mode/shell'

type FileEntry = { name: string; path: string; directory: boolean }
type TextFile = { content: string; revision: string }
type OpenFile = TextFile & { path: string }

const lineEndings = /\r\n?|\n/g
const editorLanguages = {
  json: [json()],
  md: [markdown()],
  markdown: [markdown()],
  yaml: [yaml()],
  sh: [StreamLanguage.define(shell)],
}
const plainText: never[] = []

function editorExtensions(path: string) {
  const extension = path.slice(path.lastIndexOf('.') + 1).toLowerCase()
  switch (extension) {
    case 'json':
    case 'md':
    case 'markdown':
    case 'yaml':
    case 'sh':
      return editorLanguages[extension]
    case 'yml':
      return editorLanguages.yaml
    case 'bash':
      return editorLanguages.sh
    default:
      return plainText
  }
}

function applyEditorChanges(content: string, update: ViewUpdate, newLine: string) {
  // CodeMirror offsets count each line break as one character.
  const lineStarts = [0]
  for (const match of content.matchAll(lineEndings)) {
    lineStarts.push(match.index + match[0].length)
  }

  function fileOffset(position: number) {
    const line = update.startState.doc.lineAt(position)
    return lineStarts[line.number - 1] + position - line.from
  }

  let end = 0
  const parts: string[] = []
  update.changes.iterChanges((from, to, _start, _end, inserted) => {
    parts.push(content.slice(end, fileOffset(from)), inserted.sliceString(0, inserted.length, newLine))
    end = fileOffset(to)
  })
  parts.push(content.slice(end))
  return parts.join('')
}

export default function FilesDialog({ fetchJson, onClose }: {
  fetchJson: <T>(path: string, init?: RequestInit) => Promise<T>
  onClose: () => void
}) {
  const [directories, setDirectories] = useState<Record<string, FileEntry[]>>({})
  const [file, setFile] = useState<OpenFile | null>(null)
  const [draft, setDraft] = useState('')
  const [editing, setEditing] = useState(false)
  const [opening, setOpening] = useState(false)
  const [saving, setSaving] = useState(false)
  const [treeError, setTreeError] = useState('')
  const [fileError, setFileError] = useState('')
  const [saved, setSaved] = useState(false)
  const loadingDirectories = useRef(new Set<string>())
  const dirty = file !== null && draft !== file.content

  function loadDirectory(path: string) {
    const pending = loadingDirectories.current
    if (pending.has(path)) return
    pending.add(path)
    void fetchJson<{ entries: FileEntry[] }>(`/api/files/directory?path=${encodeURIComponent(path)}`)
      .then(({ entries }) => {
        setTreeError('')
        setDirectories((previous) => ({ ...previous, [path]: entries }))
      })
      .catch((err: Error) => setTreeError(`${path}：${err.message}`))
      .finally(() => pending.delete(path))
  }

  const loadRoot = useEffectEvent(() => {
    loadDirectory('/')
  })

  useEffect(() => {
    loadRoot()
  }, [])

  function mayDiscard() {
    return !dirty || window.confirm('放弃尚未保存的更改？')
  }

  async function openFile(path: string) {
    if (opening || saving || !mayDiscard()) return
    setOpening(true)
    setFileError('')
    setSaved(false)
    try {
      const loaded = await fetchJson<TextFile>(`/api/files/text?path=${encodeURIComponent(path)}`)
      setFile({ path, ...loaded })
      setDraft(loaded.content)
      setEditing(false)
    } catch (err) {
      setFileError(`${path}：${(err as Error).message}`)
    } finally {
      setOpening(false)
    }
  }

  async function save() {
    if (!file || !dirty || saving || opening) return
    setSaving(true)
    setFileError('')
    try {
      const { revision } = await fetchJson<{ revision: string }>(`/api/files/text?path=${encodeURIComponent(file.path)}`, {
        method: 'PUT',
        body: JSON.stringify({ content: draft, revision: file.revision }),
      })
      setFile({ path: file.path, content: draft, revision })
      setEditing(false)
      setSaved(true)
    } catch (err) {
      setFileError((err as Error).message)
    } finally {
      setSaving(false)
    }
  }

  function close() {
    if (!saving && mayDiscard()) onClose()
  }

  function renderEntry(entry: FileEntry) {
    const children = directories[entry.path]
    const label = (
      <Stack direction="row" spacing={1} sx={{ alignItems: 'center' }}>
        {entry.directory ? <FolderOutlined fontSize="small" /> : <DescriptionOutlined fontSize="small" />}
        <Typography variant="body2" sx={{ overflowWrap: 'anywhere' }}>{entry.name}</Typography>
      </Stack>
    )

    return (
      <TreeItem
        key={entry.path}
        itemId={entry.path}
        label={label}
        disabled={!entry.directory && (opening || saving)}
      >
        {entry.directory && (children
          ? children.length > 0
            ? children.map(renderEntry)
            : <TreeItem itemId={`empty:${entry.path}`} label="空目录" disabled />
          : <TreeItem itemId={`pending:${entry.path}`} label="尚未读取" disabled />
        )}
      </TreeItem>
    )
  }

  return (
    <Dialog open onClose={close} fullWidth maxWidth="lg" aria-labelledby="files-title">
      <DialogTitle id="files-title">文件浏览</DialogTitle>
      <DialogContent dividers>
        <Box sx={{ display: 'grid', gridTemplateColumns: { xs: 'minmax(0, 1fr)', md: 'minmax(220px, 1fr) minmax(0, 3fr)' }, gap: 2 }}>
          <Stack spacing={1} sx={{ overflow: 'auto', maxHeight: { xs: '28vh', md: '65vh' } }}>
            <Stack direction="row" sx={{ justifyContent: 'space-between', alignItems: 'center' }}>
              <Typography variant="subtitle2">服务器目录</Typography>
              <Button size="small" onClick={() => loadDirectory('/')}>刷新根目录</Button>
            </Stack>
            {treeError && <Alert severity="error">{treeError}</Alert>}
            {!directories['/'] && !treeError && <CircularProgress size={20} aria-label="正在读取目录" />}
            <SimpleTreeView
              aria-label="服务器目录"
              defaultExpandedItems={['/']}
              selectedItems={file?.path ?? null}
              onItemExpansionToggle={(_event, itemId, expanded) => {
                if (expanded) loadDirectory(itemId)
              }}
              onItemSelectionToggle={(_event, itemId, selected) => {
                if (!selected) return
                const path = itemId.slice(0, itemId.lastIndexOf('/')) || '/'
                const entry = directories[path]?.find((child) => child.path === itemId)
                if (entry && !entry.directory) void openFile(entry.path)
              }}
            >
              {renderEntry({ path: '/', name: '/', directory: true })}
            </SimpleTreeView>
          </Stack>

          <Stack spacing={1.5} sx={{ minWidth: 0 }}>
            {fileError && <Alert severity="error">{fileError}</Alert>}
            {saved && <Alert severity="success">文件已保存</Alert>}
            {opening && <CircularProgress size={20} aria-label="正在读取文件" />}
            {file ? (
              <>
                <Stack direction="row" sx={{ alignItems: 'center', justifyContent: 'space-between', flexWrap: 'wrap', gap: 1 }}>
                  <Typography variant="subtitle2" sx={{ overflowWrap: 'anywhere' }}>{file.path}</Typography>
                  <Stack direction="row" spacing={1}>
                    <Button disabled={opening || saving} onClick={() => void openFile(file.path)}>重新打开</Button>
                    {editing ? (
                      <>
                        <Button disabled={saving || opening} onClick={() => {
                          setDraft(file.content)
                          setEditing(false)
                          setFileError('')
                        }}>取消</Button>
                        <Button variant="contained" disabled={!dirty || saving || opening} onClick={() => void save()}>
                          {saving ? '保存中…' : '保存'}
                        </Button>
                      </>
                    ) : (
                      <Button variant="outlined" disabled={opening} onClick={() => {
                        setEditing(true)
                        setSaved(false)
                      }}>编辑</Button>
                    )}
                  </Stack>
                </Stack>
                <Box sx={{ border: 1, borderColor: 'divider', borderRadius: 1, overflow: 'hidden' }}>
                  <CodeMirror
                    key={`${file.path}:${file.revision}:${editing}`}
                    aria-label="文本内容"
                    value={draft.replace(lineEndings, '\n')}
                    height="min(54vh, 520px)"
                    extensions={editorExtensions(file.path)}
                    editable={editing && !saving && !opening}
                    readOnly={!editing || saving || opening}
                    onChange={(_value, update) => {
                      const newLine = file.content.match(/\r\n?|\n/)?.[0] ?? '\n'
                      setDraft((current) => applyEditorChanges(current, update, newLine))
                    }}
                  />
                </Box>
              </>
            ) : (
              <Typography color="text.secondary">选择一个 UTF-8 文本文件查看或编辑，最大 1 MiB。</Typography>
            )}
          </Stack>
        </Box>
      </DialogContent>
      <DialogActions><Button onClick={close} disabled={saving}>关闭</Button></DialogActions>
    </Dialog>
  )
}
