const adjectives = [
    "alpine", "amber", "arctic", "ashen", "auburn", "autumn", "azure", "bright", "brisk", "bronze",
    "calm", "clear", "cloudy", "cobalt", "copper", "coral", "crisp", "dappled", "dewy", "dusky",
    "eager", "ember", "fabled", "fern", "floral", "frosted", "gentle", "golden", "hazy", "hidden",
    "indigo", "ivory", "jade", "lunar", "misty", "mossy", "nordic", "pearl", "polished", "quiet",
    "rosy", "rustic", "sandy", "shaded", "silver", "still", "sunlit", "swift", "velvet", "wild",
];
const nouns = [
    "arch", "aspen", "bank", "basin", "bay", "birch", "bluff", "brook", "canyon", "cape",
    "cedar", "cliff", "cloud", "coast", "cove", "creek", "dawn", "delta", "dune", "falls",
    "field", "fjord", "forest", "glade", "glen", "grove", "harbor", "heath", "hill", "hollow",
    "isle", "lake", "larch", "leaf", "marsh", "meadow", "mesa", "orchard", "peak", "pine",
    "pond", "reef", "ridge", "river", "shore", "spring", "stone", "summit", "vale", "willow",
];
export function suggestMachineName(existingNames) {
    const taken = new Set(existingNames);
    const count = adjectives.length * nouns.length;
    const start = Math.floor(Math.random() * count);
    const nameAt = (index) => adjectives[Math.floor(index / nouns.length)] + "-" + nouns[index % nouns.length];
    for (let offset = 0; offset < count; offset++) {
        const name = nameAt((start + offset) % count);
        if (!taken.has(name))
            return name;
    }
    const base = nameAt(start);
    let suffix = 2;
    while (taken.has(base + "-" + suffix))
        suffix++;
    return base + "-" + suffix;
}
