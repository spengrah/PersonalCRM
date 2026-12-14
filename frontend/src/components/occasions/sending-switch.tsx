import { clsx } from 'clsx'

/** The Sending switch: the Holiday Cards tab's rows and the contact page's Holiday card line. */
export function SendingSwitch({
  checked,
  label,
  onChange,
}: {
  checked: boolean
  /** The switch's accessible name. */
  label: string
  onChange: (next: boolean) => void
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={label}
      onClick={() => onChange(!checked)}
      className="flex h-11 items-center sm:h-6"
    >
      <span
        aria-hidden="true"
        className={clsx(
          'relative inline-block h-6 w-11 rounded-full transition-colors',
          checked ? 'bg-blue-600' : 'bg-gray-300'
        )}
      >
        <span
          className={clsx(
            'absolute left-0 top-0.5 h-5 w-5 rounded-full bg-white shadow transition-transform',
            checked ? 'translate-x-[22px]' : 'translate-x-0.5'
          )}
        />
      </span>
    </button>
  )
}
