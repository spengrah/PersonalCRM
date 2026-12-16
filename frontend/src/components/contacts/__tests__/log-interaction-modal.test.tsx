import { describe, expect, it, vi, beforeEach } from 'vitest'
import { fireEvent, render, screen, waitFor } from '@testing-library/react'

import { LogInteractionModal } from '../log-interaction-modal'

const mocks = vi.hoisted(() => ({ mutateAsync: vi.fn() }))
vi.mock('@/hooks/use-interactions', () => ({
  useCreateInteraction: () => ({ mutateAsync: mocks.mutateAsync, isPending: false }),
}))
vi.mock('@/hooks/use-accelerated-time', () => ({
  useAcceleratedTime: () => ({ currentTime: new Date('2026-06-15T12:00:00Z') }),
}))

beforeEach(() => {
  mocks.mutateAsync.mockReset().mockResolvedValue({})
})

function renderModal() {
  const onClose = vi.fn()
  render(<LogInteractionModal contactId="contact-a" contactName="Contact A" onClose={onClose} />)
  return onClose
}

describe('LogInteractionModal', () => {
  it('sends a picked date alone, for the server to read in its own timezone', async () => {
    const onClose = renderModal()
    fireEvent.change(screen.getByTestId('log-interaction-date-input'), {
      target: { value: '2024-01-15' },
    })
    fireEvent.click(screen.getByRole('button', { name: 'Log' }))

    await waitFor(() => expect(onClose).toHaveBeenCalled())
    expect(mocks.mutateAsync).toHaveBeenCalledWith({
      contactId: 'contact-a',
      data: { direction: 'mutual', occurred_at: '2024-01-15' },
    })
  })

  it('sends no occurred_at when the date is left as today, so the server stamps the time', async () => {
    const onClose = renderModal()
    fireEvent.click(screen.getByRole('button', { name: 'Log' }))

    await waitFor(() => expect(onClose).toHaveBeenCalled())
    expect(mocks.mutateAsync).toHaveBeenCalledWith({
      contactId: 'contact-a',
      data: { direction: 'mutual' },
    })
  })
})
