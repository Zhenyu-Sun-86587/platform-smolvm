import { t } from "../../i18n"
import { Globe2, RefreshCw } from "lucide-react"
import type { Machine } from "../../../../sdk/typescript/src/index"
import { machineIngressPath, type MachineIngress } from "../../../../sdk/typescript/src/machine-ingress"
import { Callout, Section, useRemote } from "../../common"
import type { Actions } from "../../main"
import { machineHref, pageHref } from "../../routes"
import { Button, EmptyState, PageHeader } from "../../ui"
import { DomainControls } from "./IngressControls"
import { openMachineDomain } from "./MachineWebAddress"

export function DomainsPage({ machines, error, machineId, actions, revision }: {
  machines?: Machine[]; error?: unknown; machineId?: string; actions: Actions; revision: number
}) {
  const selected = machineId ?? machines?.[0]?.machine_id
  const ingress = useRemote<MachineIngress>(selected ? machineIngressPath(selected) : "", revision)
  const listed = machines?.some(machine => machine.machine_id === selected)

  return <>
    <PageHeader title={t("Domains")} icon={<Globe2 />} />
    <Callout error={error} />
    {!selected && !error && (machines
      ? <EmptyState icon={<Globe2 size={18} />} title={t("No machines yet")} description={t("Create a machine to configure a custom HTTPS domain.")}
        action={<a href="#/machines?action=new">{t("New machine")}</a>} />
      : <p role="status">{t("Loading machines…")}</p>)}
    {selected && <Section title={t("Custom HTTPS domains")} actions={<Button variant="secondary" onClick={actions.refresh}>
      <RefreshCw size={14} /> {t("Refresh")} </Button>}>
      <div className="field-actions">
        <label className="field"><span>{t("Machine")}</span>
          <select value={selected} onChange={event => { location.hash = pageHref("domains", event.target.value) }}>
            {!listed && <option value={selected}>{machines ? t("Deleted machine", "已删除机器") : t("Loading machines…")}</option>}
            {machines?.map(machine => <option key={machine.machine_id} value={machine.machine_id}>{machine.name}</option>)}
          </select>
        </label>
        <a href={machineHref(selected, "networking")}>{t("Machine networking")}</a>
      </div>
      <Callout error={ingress.error} />
      {!ingress.data && !ingress.error && <p role="status">{t("Loading domains…")}</p>}
      {ingress.data && <DomainControls key={selected} machineID={selected} state={ingress.data}
        actions={actions} openDomain={host => openMachineDomain(selected, host)} />}
    </Section>}
  </>
}
