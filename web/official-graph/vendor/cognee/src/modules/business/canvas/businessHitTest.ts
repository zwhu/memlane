import type { BusinessEntity } from "../sceneTypes";

export interface Transform {
  x: number;
  y: number;
  k: number;
}

export function worldPoint(offsetX: number, offsetY: number, transform: Transform): [number, number] {
  return [(offsetX - transform.x) / transform.k, (offsetY - transform.y) / transform.k];
}

// Screen-space 18px hit radius, converted to world units by dividing by k —
// so the target feels the same size on screen at any zoom level. It is a pad
// AROUND the entity's drawn disc, never a substitute for it: see entityRadius.
const ENTITY_HIT_RADIUS_PX = 18;

// The radius the entity layer actually DREW this frame (businessEntityLayer
// stores it per entity), falling back to the physics radius for an entity
// that hasn't been drawn yet. Since CLO-604 decoupled render size from
// physics size the two differ by up to ~5 world units, and hit-testing the
// physics radius left the visible rim of every mid-importance node dead to
// hover and click once ENTITY_HIT_RADIUS_PX/k shrank below that gap.
function entityRadius(n: BusinessEntity): number {
  return n._rVisual ?? n._r ?? 0;
}

export interface EntityHit {
  kind: "entity";
  node: BusinessEntity;
}
export type SceneHit = EntityHit | null;

// bestD tightens as closer candidates are found — a later, farther entity
// can't unseat an already-closer one even if it would pass the initial
// screen-space threshold on its own.
//
// stickyId short-circuits the search to whatever's already hovered, as long
// as the cursor is still within ITS radius. Without this, re-running this
// same test every animation frame (BusinessCanvas's continuous re-hover,
// needed so a hover doesn't go stale while the simulation is still settling)
// lets two entities close enough to be near-tied in distance flip the
// winner from frame to frame — and since the hovered entity's label always
// wins pickNonOverlappingLabels' priority tie-break, that flip visibly
// swaps which neighboring label is showing every frame, reading as the
// whole hover trembling rather than holding steady.
export function hitTestEntity(
  entities: BusinessEntity[],
  mx: number,
  my: number,
  k: number,
  stickyId?: string | null,
): BusinessEntity | null {
  const threshold = ENTITY_HIT_RADIUS_PX / k;
  if (stickyId) {
    const current = entities.find((n) => n.id === stickyId);
    if (current && current.x != null && current.y != null) {
      const d = Math.hypot(current.x - mx, current.y - my);
      if (d < entityRadius(current) + threshold) return current;
    }
  }
  let best: BusinessEntity | null = null;
  let bestDist = threshold;
  entities.forEach((n) => {
    if (n.x == null || n.y == null) return;
    const d = Math.hypot(n.x - mx, n.y - my);
    if (d < entityRadius(n) + bestDist && d < (best ? bestDist : Infinity)) {
      best = n;
      bestDist = d;
    }
  });
  return best;
}

// Shared by hover and click (customer_tutorial.html:6567 mousemove, :6269
// click) — the click handler in the export does no picking of its own, so a
// real implementation reuses this rather than adding new distance math.
export function hitTestScene(
  offsetX: number,
  offsetY: number,
  transform: Transform,
  entities: BusinessEntity[],
  stickyEntityId?: string | null,
): SceneHit {
  const [mx, my] = worldPoint(offsetX, offsetY, transform);
  const entityHit = hitTestEntity(entities, mx, my, transform.k, stickyEntityId);
  return entityHit ? { kind: "entity", node: entityHit } : null;
}
