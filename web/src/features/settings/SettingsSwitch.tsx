import styles from "./settings.module.css"

type Props = {
  label: string
  checked: boolean
  disabled?: boolean
  description: string
  onChange: () => void
}

export function SettingsSwitch({ label, checked, disabled, description, onChange }: Props) {
  return <button type="button" className={styles.modeSwitch} role="switch" aria-checked={checked}
    aria-label={label} aria-describedby={description} disabled={disabled} onClick={onChange}><span /></button>
}
