const adjectives = ["amber", "bright", "calm", "clear", "quiet", "silver"]
const nouns = ["cedar", "cloud", "field", "lake", "pine", "river"]

export function suggestMachineName(): string {
  const random = crypto.getRandomValues(new Uint16Array(3))
  return `${adjectives[random[0] % adjectives.length]}-${nouns[random[1] % nouns.length]}-${random[2].toString(36)}`
}
