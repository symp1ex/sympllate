export type WordSelection = { id: string; files: string[] | null }

export type WordBatchRequest = {
  selectionId: string
  source: string
  target: string
  translateImages: boolean
}

export type WordFileStatus = {
  name: string
  state: 'pending' | 'processing' | 'completed' | 'failed' | 'cancelled'
  stage?: 'read' | 'convert' | 'translate' | 'images' | 'save'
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
