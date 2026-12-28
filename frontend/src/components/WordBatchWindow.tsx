import { useEffect, useRef, useState } from 'react'
import type { ClientConfig, Language } from '../api'
import { errorMessage } from '../api'
import { defaultConcreteSource, nonCollidingTarget } from '../languageDefaults'
import { cancelWordBatch, openWordBatchResults, pollWordBatch, selectWordBatchFiles, startWordBatch, txtEncodings } from '../wordBatchApi'
import type { TXTEncoding, WordBatchStatus, WordFileStatus, WordSelection } from '../wordBatchApi'
import { ErrorMessage } from './ErrorMessage'
import { LanguageSelect } from './LanguageSelect'

const stageLabels: Record<NonNullable<WordFileStatus['stage']>, string> = {
  read: 'Reading file',
  decode: 'Decoding TXT',
  convert: 'Converting DOC',
  translate: 'Translating text',
  images: 'Translating images',
  save: 'Saving file',
}

const fileLabels: Record<WordFileStatus['state'], string> = {
  pending: 'Queued',
  processing: 'Processing',
  completed: 'Completed',
  failed: 'Failed',
  cancelled: 'Cancelled',
}

const batchLabels: Record<WordBatchStatus['state'], string> = {
  processing: 'Processing',
  completed: 'Completed',
  completed_with_errors: 'Completed with errors',
  cancelled: 'Cancelled',
}

export function WordBatchWindow({ config, languages }: { config: ClientConfig; languages: Language[] }) {
  const pair = config.defaultLanguagePair
  const [source, setSource] = useState(() => defaultConcreteSource(languages, pair.second))
  const [target, setTarget] = useState(() => nonCollidingTarget(source, pair.first, pair.first, pair.second))
  const [translateImages, setTranslateImages] = useState(false)
  const [txtEncoding, setTxtEncoding] = useState<TXTEncoding>('auto')
  const [selection, setSelection] = useState<WordSelection | null>(null)
  const [status, setStatus] = useState<WordBatchStatus | null>(null)
  const [working, setWorking] = useState(false)
  const [cancelling, setCancelling] = useState(false)
  const [error, setError] = useState('')
  const [pollRetry, setPollRetry] = useState(0)
  const [pollFailed, setPollFailed] = useState(false)
  const mounted = useRef(false)

  const activeID = status?.state === 'processing' ? status.id : ''
  const disabled = working || activeID !== ''

  useEffect(() => {
    mounted.current = true
    const closeOnEscape = (event: KeyboardEvent) => { if (event.key === 'Escape') void window.WindowClose() }
    window.addEventListener('keydown', closeOnEscape)
    return () => {
      mounted.current = false
      window.removeEventListener('keydown', closeOnEscape)
    }
  }, [])

  useEffect(() => {
    if (!activeID) return
    const controller = new AbortController()
    void pollWordBatch(activeID, setStatus, controller.signal).catch((caught) => {
      if (controller.signal.aborted) return
      setError(errorMessage(caught))
      setPollFailed(true)
    })
    return () => controller.abort()
  }, [activeID, pollRetry])

  const choose = async () => {
    setWorking(true)
    setError('')
    try {
      const next = await selectWordBatchFiles()
      if (mounted.current && next.id && next.files?.length) {
        setSelection(next)
        setStatus(null)
      }
    } catch (caught) {
      if (mounted.current) setError(errorMessage(caught))
    } finally {
      if (mounted.current) setWorking(false)
    }
  }

  const start = async () => {
    if (!selection?.files) return
    setWorking(true)
    setError('')
    setCancelling(false)
    setPollFailed(false)
    try {
      const id = await startWordBatch({ selectionId: selection.id, source, target, translateImages, txtEncoding })
      if (!mounted.current) return
      setStatus({ id, state: 'processing', processed: 0, files: selection.files.map((name) => ({ name, state: 'pending' })) })
      setSelection(null)
    } catch (caught) {
      if (mounted.current) setError(errorMessage(caught))
    } finally {
      if (mounted.current) setWorking(false)
    }
  }

  const cancel = async () => {
    setCancelling(true)
    try { await cancelWordBatch(activeID) }
    catch (caught) {
      if (!mounted.current) return
      setError(errorMessage(caught))
      setCancelling(false)
    }
  }

  const openResults = async () => {
    if (!status) return
    try { await openWordBatchResults(status.id) }
    catch (caught) { if (mounted.current) setError(errorMessage(caught)) }
  }

  const files: WordFileStatus[] = status?.files ?? selection?.files?.map((name) => ({ name, state: 'pending' })) ?? []
  return (
    <main className="batch-window-shell">
      <section className="batch-panel" aria-label="Batch file translation">
        <div className="batch-heading-row word-batch-heading">
          <button type="button" disabled={disabled} onClick={() => void choose()}>Select files</button>
          <div className="word-batch-options">
            <label className="batch-debug">
              <input type="checkbox" checked={translateImages} disabled={disabled} onChange={(event) => setTranslateImages(event.target.checked)} />
              Translate images in .doc/.docx
            </label>
            <label className="word-batch-encoding">
              <span>TXT encoding</span>
              <select value={txtEncoding} disabled={disabled} onChange={(event) => {
                const encoding = txtEncodings.find(({ value }) => value === event.target.value)
                if (encoding) setTxtEncoding(encoding.value)
              }}>
                {txtEncodings.map(({ value, label }) => <option value={value} key={value}>{label}</option>)}
              </select>
            </label>
          </div>
        </div>
        <div className="batch-language-row">
          <LanguageSelect id="word-source" label="Source language" value={source} languages={languages} allowAuto={false} disabled={disabled}
            onChange={(next) => { setSource(next); setTarget(nonCollidingTarget(next, target, pair.first, pair.second)) }} />
          <button className="swap" type="button" aria-label="Swap languages" disabled={disabled || !source || !target}
            onClick={() => { setSource(target); setTarget(source) }}>⇄</button>
          <LanguageSelect id="word-target" label="Target language" value={target} languages={languages} allowAuto={false} disabled={disabled} onChange={setTarget} />
          {activeID
            ? <button type="button" disabled={cancelling} onClick={() => void cancel()}>{cancelling ? 'Cancelling…' : 'Cancel'}</button>
            : <button className="primary" type="button" disabled={working || !selection || !source || !target || source === target} onClick={() => void start()}>Start batch</button>}
        </div>
        {status && <div className="batch-status">
          <div role="status"><strong>{batchLabels[status.state]}</strong><span>{status.processed} of {files.length}</span></div>
          <progress aria-label="Files processed" value={status.processed} max={files.length} />
          {files.some((file) => file.output) && <div><button type="button" onClick={() => void openResults()}>Open results folder</button></div>}
        </div>}
        {pollFailed && activeID && <button type="button" onClick={() => { setError(''); setPollFailed(false); setPollRetry((value) => value + 1) }}>Retry progress</button>}
        {error && <ErrorMessage message={error} />}
        {files.length > 0 && <ul aria-label="Selected files">
          {files.map((file, index) => <li key={`${index}:${file.name}`}>
            <strong>{file.name}</strong> · {file.stage ? stageLabels[file.stage] : fileLabels[file.state]}
            {file.output && <div>Result: {file.output}</div>}
            {file.error && <ErrorMessage message={file.error} />}
            {file.warnings?.map((warning) => <div className="notice" key={warning}>{warning}</div>)}
          </li>)}
        </ul>}
      </section>
    </main>
  )
}
