export type WordSelection = { id: string; files: string[] | null }

export const txtEncodings = [
  { value: 'auto', label: 'Auto' },
  { value: 'utf-8', label: 'UTF-8' },
  { value: 'utf-16le', label: 'UTF-16 LE' },
  { value: 'utf-16be', label: 'UTF-16 BE' },
  { value: 'windows-1251', label: 'Windows-1251' },
  { value: 'windows-1252', label: 'Windows-1252' },
  { value: 'cp866', label: 'CP866' },
  { value: 'koi8-r', label: 'KOI8-R' },
] as const

export type TXTEncoding = typeof txtEncodings[number]['value']

export type WordBatchRequest = {
  selectionId: string
  source: string
  target: string
  translateImages: boolean
  txtEncoding?: TXTEncoding
}

export type WordFileStatus = {
  name: string
  state: 'pending' | 'processing' | 'completed' | 'failed' | 'cancelled'
  stage?: 'read' | 'decode' | 'convert' | 'translate' | 'images' | 'save'
  output?: string
  error?: string
  warnings?: string[]
}

export type WordBatchStatus = {
  id: string
  state: 'processing' | 'completed' | 'completed_with_errors' | 'cancelled'
  processed: number
  files: WordFileStatus[]
}

declare global {
  interface Window {
    OpenWordBatchWindow(): Promise<void>
    SelectWordBatchFiles(): Promise<WordSelection>
    StartWordBatch(request: WordBatchRequest): Promise<string>
    GetWordBatchStatus(id: string): Promise<WordBatchStatus>
    CancelWordBatch(id: string): Promise<void>
    OpenWordBatchResults(id: string): Promise<void>
  }
}

export function openWordBatchWindow() { return window.OpenWordBatchWindow() }
export function selectWordBatchFiles() { return window.SelectWordBatchFiles() }
export function startWordBatch(request: WordBatchRequest) { return window.StartWordBatch(request) }
export function cancelWordBatch(id: string) { return window.CancelWordBatch(id) }
export function openWordBatchResults(id: string) { return window.OpenWordBatchResults(id) }

export async function pollWordBatch(
  id: string,
  onStatus: (status: WordBatchStatus) => void,
  signal: AbortSignal,
  intervalMilliseconds = 350,
) {
  while (!signal.aborted) {
    const status = await window.GetWordBatchStatus(id)
    if (signal.aborted) return
    onStatus(status)
    if (status.state !== 'processing') return
    await new Promise<void>((resolve) => window.setTimeout(resolve, intervalMilliseconds))
  }
}
