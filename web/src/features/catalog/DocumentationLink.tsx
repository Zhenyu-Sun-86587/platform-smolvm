import { t } from "../../i18n"
import { BookOpen } from "lucide-react"

const docs = "https://github.com/Zhenyu-Sun-86587/platform-smolvm/tree/deep-runtime/main/docs/deep-runtime"

export function DocumentationLink({ className, icon = true }: { className?: string; icon?: boolean }) {
  return <a className={className} data-slot="console-button" data-variant="secondary" data-size="md" href={docs}>
    {icon && <BookOpen size={14} />} {t("Documentation", "文档")}</a>
}
