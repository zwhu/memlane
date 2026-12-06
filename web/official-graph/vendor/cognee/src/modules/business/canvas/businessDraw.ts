import type { BusinessEntity, SemanticLink } from "../sceneTypes";
import type { BusinessGraphNode } from "../types";
import type { ColorEncoding } from "../colorEncoding";
import type { Transform } from "./businessHitTest";
import { drawEntities, computeVisibleEntityIds } from "./businessEntityLayer";
import { drawDocumentBadges, drawPlumbingLayer } from "./businessAuxLayers";
import { drawSourceHulls } from "./businessSourceHulls";
import { quadraticPoint, hashSeed } from "./businessCanvasHelpers";
import { edgeKey } from "./businessGraphFocus";

// Who opened this spotlight. Four producers set `spotlight` with four
// different window widths and only one of them has an agent behind it, so
// anything that annotates a spotlight (CLO-606's agent marker) has to be
// able to tell them apart — "some spotlight is active" is not the same
// question as "the asking agent's answer is on screen".
export type SpotlightSource = "answer" | "trace" | "insight" | "whatIf";

export interface Spotlight {
  ids: Set<string>;
  // Both bounds, not just `until`: the three producers use three different
  // window widths (9s answer, 1.8s trace step, 12s what-if), so a consumer
  // that needs "how far into this window are we" can only get it by
  // assuming one — which is exactly how the marker's fade envelope ended up
  // hardcoding 9000ms and reading a negative elapsed on the 12s window.
  startedAt: number;
  until: number;
  source: SpotlightSource;
  question?: string;
}

export interface DrawState {
  transform: Transform;
  level: number;
  entities: BusinessEntity[];
  semanticLinks: SemanticLink[];
  docLinks: SemanticLink[];
  byId: Record<string, BusinessEntity | BusinessGraphNode>;
  encoding: ColorEncoding;
  sourceNames: string[];
  newbornAt: Record<string, number>;
  hoveredId: string | null;
  selectedId: string | null;
  spotlight: Spotlight | null;
  focusSets: Set<string> | null;
  entityType: Record<string, string>;
  reducedMotion: boolean;
  importanceMax: number;
  // The shortest path between two shift-clicked entities (useShortestPath) —
  // empty sets when no path is active. edgeKeys use businessGraphFocus's
  // undirected edgeKey so a rendered link's (source,target) order never
  // matters for the lookup.
  pathIds: Set<string>;
  pathEdgeKeys: Set<string>;
  // Records-level inputs (see BrainState) — each pipeline leftover node and
  // the entity it links to, so drawPlumbingLayer places it meaningfully.
  plumbingNodes: BusinessGraphNode[];
  plumbingEntityId: Record<string, string>;
  // Precomputed once per brainState (computeBrainState) instead of being
  // resorted/rebuilt every draw frame — importanceCut only depends on
  // entities' importance values, connectedIds only on semanticLinks, and
  // neither changes between frames of the same graph.
  importanceCut: number;
  connectedIds: Set<string>;
}

// The source's own demo graphs never exceed a few dozen semantic links, so
// drawing every one at a fixed opacity never had to reckon with volume. A
// real ingested dataset (a code repo, years of CRM activity) can have
// thousands — at a fixed opacity those don't read as "connected", they read
// as a solid hairball. Fading in proportion to volume keeps a small graph's
// links exactly as visible as before (no fade below the threshold) while a
// dense one recedes into a texture instead of dominating the canvas.
const DENSE_LINK_THRESHOLD = 400;
// Lowered from 0.15 and squared below (UX audit, 2026-08-21): a several-
// hundred-entity ingested dataset routinely clears several thousand semantic
// links, and the original linear threshold/count falloff still floored at
// 15% opacity — visible enough that the RESTING (nothing hovered/selected)
// canvas still read as a hairball on staging screenshots. Squaring the ratio
// falls off much faster past the threshold while leaving anything AT or
// below it (fade=1, untouched) exactly as before; the lower floor only
// matters once the squared term already undershoots it. Highlighted links
// (hover/selection/spotlight/path) bypass this fade entirely — see
// `highlighted ? 1 : ...` below — so this only mutes the idle state, never
// interactivity. Starting values, not measured against a specific dataset —
// tune against a real dense screenshot before treating these as final.
const MIN_DENSITY_FADE = 0.06;
const DENSITY_FADE_EXPONENT = 2;
const PARTICLE_TRAVEL_MS = 2200;

// Exported so it can be unit-tested without reaching into the draw loop
// (drawSemanticLinks itself isn't exported — see computeTypeFadeKMax above
// for the same "pull the pure formula out" pattern in this file).
export function computeLinkDensityFade(linkCount: number): number {
  if (linkCount <= DENSE_LINK_THRESHOLD) return 1;
  return Math.max(MIN_DENSITY_FADE, Math.pow(DENSE_LINK_THRESHOLD / linkCount, DENSITY_FADE_EXPONENT));
}

// Ports the semantic-link draw block (customer_tutorial.html ~7180): a
// slight quadratic-curve bow (perpendicular offset = 0.12 * length), not a
// straight line — and three distinct treatments, not two. Amber is reserved
// for a link between two entities BOTH in the current spotlight (the same
// "amber = live signal" convention colorForSet already guards); a bridge
// (cross-source) link gets a bone/white tone, never amber — this was
// drawing bridges in amber before, which quietly broke that convention.
//
// A fourth, source-less treatment: any link touching the CLICKED entity
// (selectedId) draws in the same bone tone as its selection ring, at full
// opacity regardless of density fade or spotlight dimming — click-to-select
// itself has no source equivalent (new in this port), and without this a
// selected node's ring had nothing showing what it actually connects to.
// A fifth, green treatment marks the shortest-path highlight (also new,
// see useShortestPath) and wins over all the others — it's the one thing
// the user explicitly asked to trace, so it should never lose to "this
// link also happens to be in the live spotlight."
function drawLinkRelationLabel(
  ctx: CanvasRenderingContext2D,
  text: string,
  x: number,
  y: number,
  transformK: number,
): void {
  const fontSize = 10 / Math.sqrt(transformK);
  ctx.textAlign = "center";
  ctx.font = `500 ${fontSize}px ui-monospace, monospace`;
  const tw = ctx.measureText(text).width;
  ctx.fillStyle = "rgba(14,21,38,0.88)";
  ctx.beginPath();
  ctx.roundRect(x - tw / 2 - 5, y - fontSize, tw + 10, fontSize + 4, 7);
  ctx.fill();
  ctx.fillStyle = "rgba(233,238,246,0.9)";
  ctx.fillText(text, x, y);
}

function drawSemanticLinks(
  ctx: CanvasRenderingContext2D,
  state: DrawState,
  entityById: Record<string, BusinessEntity>,
  alpha: number,
  dimmed: number,
  now: number,
  visibleEntityIds: Set<string>,
): void {
  const spotIds = state.spotlight && now < state.spotlight.until ? state.spotlight.ids : null;
  const densityFade = computeLinkDensityFade(state.semanticLinks.length);
  state.semanticLinks.forEach((l) => {
    const s = entityById[l._sid], t = entityById[l._tid];
    if (!s || !t || s.x == null || t.x == null || s.y == null || t.y == null) return;
    // Same gate drawEntities uses to decide whether an endpoint is actually
    // drawn (focus lens, importance cut, newborn fade) — a link to a hidden
    // endpoint used to still draw at full length, reading as a loose,
    // unconnected line to nothing.
    if (!visibleEntityIds.has(s.id) || !visibleEntityIds.has(t.id)) return;
    const inSpot = spotIds ? spotIds.has(s.id) && spotIds.has(t.id) : false;
    const touchesSelected = state.selectedId !== null && (s.id === state.selectedId || t.id === state.selectedId);
    const inPath = state.pathEdgeKeys.has(edgeKey(l._sid, l._tid));
    const highlighted = inPath || inSpot || touchesSelected;
    // Focus-mode: once something is selected, links that neither touch it
    // nor sit on an active path recede further — the same "everyone but
    // the neighborhood fades" the entity layer applies below.
    const focusDim = state.selectedId !== null && !highlighted ? 0.25 : 1;
    const dx = t.x - s.x, dy = t.y - s.y;
    const mx = (s.x + t.x) / 2 - dy * 0.12, my = (s.y + t.y) / 2 + dx * 0.12;
    ctx.beginPath();
    ctx.moveTo(s.x, s.y);
    ctx.quadraticCurveTo(mx, my, t.x, t.y);
    ctx.globalAlpha = highlighted ? 1 : alpha * densityFade * focusDim;
    if (inPath) {
      ctx.strokeStyle = "#56DB7D";
      ctx.lineWidth = 2 / state.transform.k;
    } else if (inSpot) {
      ctx.strokeStyle = "#F5A83C";
      ctx.lineWidth = 1.8 / state.transform.k;
    } else if (touchesSelected) {
      ctx.strokeStyle = "#E9EEF6";
      ctx.lineWidth = 1.8 / state.transform.k;
    } else if (l._bridge) {
      ctx.strokeStyle = `rgba(233,238,246,${0.42 * dimmed})`;
      ctx.lineWidth = 1.4 / state.transform.k;
    } else {
      ctx.strokeStyle = `rgba(126,140,166,${0.4 * dimmed})`;
      ctx.lineWidth = 1.1 / state.transform.k;
    }
    ctx.stroke();
    // The relation name — invisible at the instance layer otherwise — only
    // for links a click or a path actually calls out, so it answers "how
    // are these two connected" instead of adding more label soup.
    if ((touchesSelected || inPath) && l.relation) {
      const [lx, ly] = quadraticPoint(s.x, s.y, mx, my, t.x, t.y, 0.5);
      drawLinkRelationLabel(ctx, String(l.relation).replace(/_/g, " "), lx, ly, state.transform.k);
    }
    if (!state.reducedMotion && state.semanticLinks.length <= DENSE_LINK_THRESHOLD) {
      const travelT = ((now / PARTICLE_TRAVEL_MS + hashSeed(l._sid + l._tid)) % 1 + 1) % 1;
      const [px, py] = quadraticPoint(s.x, s.y, mx, my, t.x, t.y, travelT);
      ctx.globalAlpha = ctx.globalAlpha * Math.sin(travelT * Math.PI);
      ctx.beginPath();
      ctx.arc(px, py, 1.3 / state.transform.k, 0, Math.PI * 2);
      ctx.fillStyle = inPath ? "#56DB7D" : inSpot ? "#F5A83C" : touchesSelected ? "#E9EEF6" : "#43D9E8";
      ctx.fill();
    }
    ctx.globalAlpha = 1;
  });
}

export function draw(
  ctx: CanvasRenderingContext2D,
  state: DrawState,
  now: number,
  visibleIdsOut?: Set<string>,
): void {
  visibleIdsOut?.clear();
  const spotlightActive = state.spotlight !== null && now < state.spotlight.until;
  const dimmed = spotlightActive ? 0.16 : 1;

  if (state.level <= 1) {
    drawSourceHulls(
      ctx, state.entities, state.sourceNames, state.encoding, state.focusSets,
      dimmed, state.transform.k,
    );
  }
  const entityById: Record<string, BusinessEntity> = {};
  state.entities.forEach((n) => { entityById[n.id] = n; });
  const visibleEntityIds = computeVisibleEntityIds(state, now);
  visibleEntityIds.forEach((id) => visibleIdsOut?.add(id));
  drawSemanticLinks(ctx, state, entityById, 1, dimmed, now, visibleEntityIds);
  if (state.level >= 2) drawDocumentBadges(ctx, state, entityById);
  drawEntities(ctx, state, 1, dimmed, now, visibleEntityIds);
  if (state.level === 3) {
    drawPlumbingLayer(
      ctx, state.plumbingNodes, state.plumbingEntityId, entityById, state.transform.k,
      state.focusSets,
    );
  }
}
