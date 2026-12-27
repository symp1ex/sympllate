import assert from 'node:assert/strict'
import test from 'node:test'
import { cancelWordBatch, openWordBatchResults, openWordBatchWindow, pollWordBatch, selectWordBatchFiles, startWordBatch, txtEncodings } from '../src/wordBatchApi.ts'
import type { WordBatchRequest, WordBatchStatus } from '../src/wordBatchApi.ts'

test('Word batch uses native selection and keeps image translation an explicit option', async () => {
  const calls: unknown[] = []
  Object.defineProperty(globalThis, 'window', { configurable: true, value: {
    OpenWordBatchWindow: async () => { calls.push('window') },
    SelectWordBatchFiles: async () => ({ id: 'native', files: ['one.doc', 'two.docx'] }),
    StartWordBatch: async (request: WordBatchRequest) => { calls.push(request); return 'word-1' },
    CancelWordBatch: async (id: string) => { calls.push(['cancel', id]) },
    OpenWordBatchResults: async (id: string) => { calls.push(['results', id]) },
  } })
  await openWordBatchWindow()
  const selection = await selectWordBatchFiles()
  assert.deepEqual(selection.files, ['one.doc', 'two.docx'])
  const request = { selectionId: selection.id, source: 'en', target: 'ru', translateImages: false }
  assert.equal(await startWordBatch(request), 'word-1')
  await startWordBatch({ ...request, translateImages: true })
  await cancelWordBatch('word-1')
  await openWordBatchResults('word-1')
  assert.deepEqual(calls, ['window', request, { ...request, translateImages: true }, ['cancel', 'word-1'], ['results', 'word-1']])
})

test('file batch offers Auto and all explicit TXT encodings and sends the chosen value', async () => {
  assert.deepEqual(txtEncodings.map(({ label }) => label), [
    'Auto', 'UTF-8', 'UTF-16 LE', 'UTF-16 BE', 'Windows-1251', 'Windows-1252', 'CP866', 'KOI8-R',
  ])
  const calls: WordBatchRequest[] = []
  Object.defineProperty(globalThis, 'window', { configurable: true, value: {
    SelectWordBatchFiles: async () => ({ id: 'mixed', files: ['one.txt', 'two.doc', 'three.docx'] }),
    StartWordBatch: async (request: WordBatchRequest) => { calls.push(request); return 'word-2' },
  } })
  const selection = await selectWordBatchFiles()
  assert.deepEqual(selection.files, ['one.txt', 'two.doc', 'three.docx'])
  const request = { selectionId: selection.id, source: 'en', target: 'ru', translateImages: true }
  await startWordBatch({ ...request, txtEncoding: 'auto' })
  await startWordBatch({ ...request, txtEncoding: 'koi8-r' })
  assert.deepEqual(calls, [{ ...request, txtEncoding: 'auto' }, { ...request, txtEncoding: 'koi8-r' }])
})

test('Word batch polls through document-local failures and then stops', async () => {
  const failure = { name: 'bad.doc', state: 'failed', error: 'DOC conversion failed' } as const
  const statuses: WordBatchStatus[] = [
    { id: 'word-1', state: 'processing', processed: 1, files: [failure, { name: 'good.docx', state: 'processing', stage: 'translate' }] },
    { id: 'word-1', state: 'completed_with_errors', processed: 2, files: [failure, { name: 'good.docx', state: 'completed', output: 'good.docx' }] },
  ]
  let index = 0
  Object.defineProperty(globalThis, 'window', { configurable: true, value: {
    setTimeout: globalThis.setTimeout, GetWordBatchStatus: async () => statuses[index++]!,
  } })
  const observed: WordBatchStatus[] = []
  await pollWordBatch('word-1', (status) => observed.push(status), new AbortController().signal, 0)
  assert.deepEqual(observed, statuses)
  assert.equal(index, 2)
})

test('Word batch ignores a status that resolves after polling is aborted', async () => {
  const controller = new AbortController()
  Object.defineProperty(globalThis, 'window', { configurable: true, value: {
    GetWordBatchStatus: async () => {
      controller.abort()
      return { id: 'word-1', state: 'cancelled', processed: 0, files: [] }
    },
  } })
  await pollWordBatch('word-1', () => assert.fail('updated an unmounted window'), controller.signal, 0)
})
