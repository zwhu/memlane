// What the canvas, the minimap and the rails paint a node, a type or a source
// with. Every layer asks this instead of reading BrainState.setColor itself:
// the rule "fill = the source's color" used to be written separately in five
// canvas files, so adding a second encoding (category) meant an if/else in
// each of them. Inputs are set NAMES (setsOf already resolves a node's sets),
// which keeps this module free of any node shape and of computeBrainState.
export type ColorMode = "source";

export interface ColorEncoding {
  // A code entity is painted by its code type; everything else by its source
  // (source mode) or by its entity type (type mode).
  entityFill: (sets: string[], type?: string) => string;
  // The second ring around an entity that spans several sources or carries
  // agent session memory; null when it has neither.
  entityRing: (sets: string[]) => string | null;
  documentFill: (sets: string[]) => string;
  sourceColor: (name: string) => string;
}

// One source (a repository) holds thousands of code nodes, so source color
// cannot tell a module from a symbol from a dependency; the code type can.
// Validated on the canvas color (#0E1526) in CODE_GROUP_ORDER order, the order
// the types sit around a territory, so neighbouring sectors differ for
// color-vision deficiency and for full-color readers (worst neighbour dE 9.2
// and 16.5). Not every pair clears those floors, which no six colors can, so
// two non-neighbouring types can be close. None is near the reserved amber,
// cyan or green. Types without an entry here (file and test references,
// extraction accounts, storage) keep their source color.
export const CODE_TYPE_COLORS: Record<string, string> = {
  CodeModule: "#cb5ab7",
  CodeSymbol: "#7a7af5",
  ExternalDependency: "#768b09",
  CodeInsight: "#c43766",
  ApiEndpoint: "#0a72da",
  CodeRepository: "#bd4d00",
};

// Color maps are keyed by names an LLM chose (entity types) or a user typed
// (sources), and a plain object answers "constructor" or "toString" with an
// inherited function. Only own keys count.
function own(map: Record<string, string>, key: string | undefined): string | undefined {
  return key !== undefined && Object.prototype.hasOwnProperty.call(map, key) ? map[key] : undefined;
}

export const ENTITY_FALLBACK_COLOR = "#8A7BD8";
export const SOURCE_FALLBACK_COLOR = "#7E8CA6";
// Amber is reserved for what is happening now (the live answer, the asking
// agent); an entity that spans sources or carries agent session memory is
// ringed in neutral white instead.
const BRIDGE_RING_COLOR = "#E9EEF6";

export function createSourceEncoding(
  setColor: Record<string, string>,
  isSessionSet: (name: string) => boolean,
): ColorEncoding {
  const colorOr = (name: string | undefined, fallback: string): string =>
    own(setColor, name) || fallback;
  const sourcesOf = (sets: string[]): string[] => sets.filter((s) => !isSessionSet(s));

  return {
    entityFill(sets, type) {
      return own(CODE_TYPE_COLORS, type) || colorOr(sourcesOf(sets)[0] || sets[0], ENTITY_FALLBACK_COLOR);
    },
    entityRing(sets) {
      const sources = sourcesOf(sets);
      const sessionMember = sets.length > sources.length;
      if (sources.length <= 1) return sessionMember ? BRIDGE_RING_COLOR : null;
      return colorOr(sources[1], BRIDGE_RING_COLOR);
    },
    documentFill(sets) {
      return colorOr(sets[0], SOURCE_FALLBACK_COLOR);
    },
    sourceColor(name) {
      return colorOr(name, SOURCE_FALLBACK_COLOR);
    },
  };
}
