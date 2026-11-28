import { useState } from "react"
import { machineLabelQuery } from "../../../../sdk/typescript/src/machine-spec"
import { Button } from "../../ui"

export { machineLabelQuery }

export function MachineLabelFilter({ selectors, onChange }: {
  selectors: readonly string[]; onChange: (selectors: string[]) => void
}) {
  const [draft, setDraft] = useState("")
  return <div>
    <form className="actions" onSubmit={event => {
      event.preventDefault()
      const selector = draft
      if (selector.trim() && !selectors.includes(selector)) onChange([...selectors, selector])
      setDraft("")
    }}>
      <label className="field"><span>Filter by label</span>
        <input value={draft} placeholder="key or key=value" onChange={event => setDraft(event.target.value)} />
      </label>
      <Button type="submit" variant="secondary" disabled={!draft.trim()}>Add filter</Button>
    </form>
    {selectors.length > 0 && <div className="actions" aria-label="Label filters">
      {selectors.map(selector => <Button key={selector} variant="ghost" aria-label={`Remove filter ${selector}`}
        onClick={() => onChange(selectors.filter(current => current !== selector))}>{selector} ×</Button>)}
    </div>}
  </div>
}
