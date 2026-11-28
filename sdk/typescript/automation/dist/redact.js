// Keep replacements stable so that line positions and bounded input are reproducible.
const credential = "[REDACTED]";
const markers = [
    /-----BEGIN [^\n-]*PRIVATE KEY-----[\s\S]*?(?:-----END [^\n-]*PRIVATE KEY-----|$)/gi,
    /\b(?:sk-(?:proj-|svcacct-|ant-api\d+-)?|gh[pousr]_|github_pat_|xox[baprs]-|sbg_|sba_|sbp_|hf_|npm_|AIza)[A-Za-z0-9_-]{8,}/g,
    /\b(?:AKIA|ASIA)[A-Z0-9]{16}\b/g,
    /\beyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\b/g,
];
const authorization = /(\b(?:bearer|basic)\s+)[A-Za-z0-9_=+./-]{8,}/gi;
const urlPassword = /(\b[a-z][a-z0-9+.-]*:\/\/[^\s:/@"'`]+:)[^\s/@"'`]+(?=@)/gi;
const namedString = /(\b[\w.-]*(?:api[_-]?key|access[_-]?key|secret|token|password|passwd|credential|authorization)[\w.-]*\s*["']?\s*(?::\s*[A-Za-z][\w.<>{}\[\]| &?]*\s*=|:|=(?!=))\s*)(["'`])(?:\\[\s\S]|(?!\2)[^\\])*?(?:\2|$)/gi;
export function sanitizeAutomationSource(content) {
    for (const pattern of markers)
        content = content.replace(pattern, credential);
    return content
        .replace(authorization, "$1" + credential)
        .replace(urlPassword, "$1" + credential)
        .replace(namedString, "$1$2" + credential + "$2");
}
