'use client'

import { useEffect, useId } from 'react'
import { Button } from '@/components/ui/button'
import type { HolidayCardExportResponse } from '@/types/generated/contact'
import { staleLabel } from './household-format'

const REASON_TEXT: Record<HolidayCardExportResponse['left_out'][number]['reason'], string> = {
  no_mailing_address: 'no mailing address',
}

function households(n: number): string {
  return `${n} household${n === 1 ? '' : 's'}`
}

// downloadCsv saves the export through a Blob link, the browser's own download path.
export function downloadCsv(result: HolidayCardExportResponse) {
  const url = URL.createObjectURL(new Blob([result.csv], { type: 'text/csv;charset=utf-8' }))
  const link = document.createElement('a')
  link.href = url
  link.download = result.filename
  document.body.appendChild(link)
  link.click()
  link.remove()
  URL.revokeObjectURL(url)
}

interface ExportDialogProps {
  result: HolidayCardExportResponse
  onShowNeedsAddress: () => void
  onClose: () => void
}

/** The report shown after an export (OCC-020). */
export function ExportDialog({ result, onShowNeedsAddress, onClose }: ExportDialogProps) {
  const titleId = useId()

  useEffect(() => {
    function handleKeyDown(e: KeyboardEvent) {
      if (e.key === 'Escape') onClose()
    }
    window.addEventListener('keydown', handleKeyDown)
    return () => window.removeEventListener('keydown', handleKeyDown)
  }, [onClose])

  return (
    <div
      className="fixed inset-0 z-50 flex items-start justify-center overflow-y-auto bg-black/30 px-4 pt-4 sm:pt-20"
      onClick={e => {
        if (e.target === e.currentTarget) onClose()
      }}
    >
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby={titleId}
        className="mb-4 w-full max-w-lg rounded-lg bg-white p-6 shadow-xl"
      >
        <h2 id={titleId} className="text-lg font-semibold text-gray-900">
          Downloaded {result.filename}
        </h2>
        <p className="mt-2 text-sm text-gray-700">{households(result.exported)} exported.</p>
        {result.left_out.length > 0 && (
          <div className="mt-4 rounded-md bg-orange-50 p-3 text-sm text-orange-900">
            <p className="font-semibold">{households(result.left_out.length)} left out</p>
            <ul className="mt-1 list-disc pl-5">
              {result.left_out.map(o => (
                <li key={o.household_id}>
                  {o.envelope_name}: {REASON_TEXT[o.reason]}
                </li>
              ))}
            </ul>
          </div>
        )}
        {result.warnings.length > 0 && (
          <div className="mt-3 rounded-md bg-amber-50 p-3 text-sm text-amber-900">
            <p className="font-semibold">{result.warnings.length} exported with a warning</p>
            <ul className="mt-1 list-disc pl-5">
              {result.warnings.flatMap(w =>
                w.stale.map(s => (
                  <li key={`${w.household_id}-${s.contact_id}`}>
                    {w.envelope_name}: {staleLabel(s, w.stale.length)}
                  </li>
                ))
              )}
            </ul>
          </div>
        )}
        <div className="mt-6 flex flex-wrap justify-end gap-3">
          {(result.left_out.length > 0 || result.warnings.length > 0) && (
            <Button variant="outline" className="min-h-11" onClick={onShowNeedsAddress}>
              Show Needs address
            </Button>
          )}
          <Button className="min-h-11" onClick={onClose}>
            Done
          </Button>
        </div>
      </div>
    </div>
  )
}
