"use client";

import { forwardRef, useCallback, useEffect, useImperativeHandle, useMemo, useRef, type MouseEvent, type RefObject } from "react";
import type { BrainState, BusinessEntity } from "../sceneTypes";
import type { ColorMode } from "../colorEncoding";
import { useBusinessSimulation } from "../simulation/useBusinessSimulation";
import { useViewportActiveIds } from "../simulation/useViewportActiveIds";
import { useBusinessCamera, computeFitScale } from "./useBusinessCamera";
import { useCanvasSize } from "./useCanvasSize";
import { hitTestScene, type SceneHit } from "./businessHitTest";
import { draw, computeTypeFadeKMax, computeInstanceAlpha, type Spotlight } from "./businessDraw";
import { drawFilaments, filamentTargets, sourcesWithEntities } from "./businessFilaments";
import { drawAmbientBackground } from "./businessAmbientBackground";
import { drawMinimap, minimapWorldPoint, minimapContains } from "./businessMinimap";
import { usePrefersReducedMotion } from "../usePrefersReducedMotion";
import {
  isSpotlightActive, cardScreenPosition, EMPTY_BRAIN_STATE,
  EMPTY_PATH_IDS, EMPTY_PATH_EDGE_KEYS,
} from "./businessCanvasHelpers";

type CardRefMap = RefObject<Record<string, HTMLElement | null>>;

export interface BusinessCanvasHandle {
  fit: (animate: boolean) => void;
  goToAltimeterLevel: (level: number) => void;
}

interface BusinessCanvasProps {
  brainState: BrainState | null;
  colorMode: ColorMode;
  selectedId: string | null;
  onSelectEntity: (entity: BusinessEntity, shiftKey: boolean) => void;
  onHover: (hit: SceneHit) => void;
  onHoverMove?: (x: number, y: number, containerWidth: number) => void;
  onBackgroundClick: () => void;
  spotlight: Spotlight | null;
  focusSets: Set<string> | null;
  focusTypes: Set<string> | null;
  onLevelChange?: (level: number, plumbing: boolean) => void;
  sourceCardRefs?: CardRefMap;
  activeDatasetId?: string | null;
  pathIds?: Set<string>;
  pathEdgeKeys?: Set<string>;
}

const BusinessCanvas = forwardRef<BusinessCanvasHandle, BusinessCanvasProps>(function BusinessCanvas(
  {
    brainState, colorMode, selectedId, onSelectEntity, onHover, onHoverMove, onBackgroundClick, spotlight, focusSets, focusTypes,
    onLevelChange, sourceCardRefs, activeDatasetId,
    pathIds, pathEdgeKeys,
  },
  ref,
) {
  const containerRef = useRef<HTMLDivElement | null>(null);
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  const hoveredIdRef = useRef<string | null>(null);
  const lastHoverKeyRef = useRef<string | null>(null);
  const rafRef = useRef<number | null>(null);
  const lastMouseRef = useRef<{ x: number; y: number } | null>(null);
  const onHoverRef = useRef(onHover);
  onHoverRef.current = onHover;
  const spotlightRef = useRef(spotlight);
  spotlightRef.current = spotlight;
  const focusSetsRef = useRef(focusSets);
  focusSetsRef.current = focusSets;
  const focusTypesRef = useRef(focusTypes);
  focusTypesRef.current = focusTypes;
  const selectedIdRef = useRef(selectedId);
  selectedIdRef.current = selectedId;
  const pathIdsRef = useRef(pathIds);
  pathIdsRef.current = pathIds;
  const pathEdgeKeysRef = useRef(pathEdgeKeys);
  pathEdgeKeysRef.current = pathEdgeKeys;
  const visibleEntityIdsRef = useRef<Set<string>>(new Set());
  const typeFadeKMaxRef = useRef(1.55);

  const { width, height, dpr } = useCanvasSize(containerRef);
  const reducedMotion = usePrefersReducedMotion();
  const noopTick = useCallback(() => {}, []);

  const brain = brainState ?? EMPTY_BRAIN_STATE;
  const encoding = brain.encodings[colorMode];
  const namesWithEntities = useMemo(() => sourcesWithEntities(brain.entities), [brain.entities]);
  const namesWithEntitiesRef = useRef(namesWithEntities);
  namesWithEntitiesRef.current = namesWithEntities;
  const { transformRef, levelRef, plumbingRef, fitToEntities, goToAltimeterLevel, centerOnWorld } =
    useBusinessCamera(canvasRef, onLevelChange);
  const activeIds = useViewportActiveIds(brain.entities, transformRef, width, height);
  const { newbornAt } = useBusinessSimulation(
    brain.entities,
    brain.graphLinks,
    brain.entityAnchors,
    brain.importanceMax,
    noopTick,
    undefined,
    activeIds,
    activeDatasetId,
  );

  useImperativeHandle(ref, () => ({
    fit: (animate) => fitToEntities(brain.entities, width, height, animate),
    goToAltimeterLevel: (level) =>
      goToAltimeterLevel(level, width, height, brain.entities, focusSetsRef.current, focusTypesRef.current, brain.entityType),
  }));

  const lastFitRef = useRef<{ datasetId: string | null; hadEntities: boolean } | undefined>(undefined);
  useEffect(() => {
    if (width === 0 || height === 0) return;
    const datasetId = activeDatasetId ?? null;
    const hasEntities = brain.entities.length > 0;
    const prev = lastFitRef.current;
    if (prev && prev.datasetId === datasetId && (prev.hadEntities || !hasEntities)) return;
    const isFirstFit = prev === undefined;
    lastFitRef.current = { datasetId, hadEntities: hasEntities };
    fitToEntities(brain.entities, width, height, !isFirstFit);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activeDatasetId, brain.entities, width, height]);

  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas || width === 0 || height === 0) return;
    canvas.width = width * dpr;
    canvas.height = height * dpr;
    canvas.style.width = `${width}px`;
    canvas.style.height = `${height}px`;
  }, [width, height, dpr]);

  useEffect(() => {
    const canvas = canvasRef.current;
    if (!canvas) return;
    const ctx = canvas.getContext("2d");
    if (!ctx) return;

    const tick = (): void => {
      ctx.save();
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      ctx.clearRect(0, 0, width, height);

      const now = performance.now();
      drawAmbientBackground(ctx, width, height, now, reducedMotion);
      const canvasRect = canvas.getBoundingClientRect();
      // Entities move every simulation tick, so the fit scale (and with it
      // the schema crossfade threshold) is a per-frame quantity — cheap, the
      // minimap already walks the same array each frame anyway.
      const typeFadeKMax = computeTypeFadeKMax(computeFitScale(brain.entities, width, height));
      typeFadeKMaxRef.current = typeFadeKMax;

      if (lastMouseRef.current) {
        // The minimap floats over the scene — entities underneath it should
        // never light up or tooltip while the cursor is on the panel.
        const overMinimap = minimapContains(lastMouseRef.current.x, lastMouseRef.current.y, width, height);
        const hit = overMinimap ? null : hitTestScene(
          lastMouseRef.current.x,
          lastMouseRef.current.y,
          transformRef.current,
          brain.typeNodes,
          brain.entities.filter((n) => visibleEntityIdsRef.current.has(n.id)),
          isSpotlightActive(spotlightRef.current),
          hoveredIdRef.current,
          typeFadeKMax,
        );
        hoveredIdRef.current = hit?.kind === "entity" ? hit.node.id : null;
        const key = hit ? `${hit.kind}:${hit.kind === "entity" ? hit.node.id : hit.node.name}` : null;
        if (key !== lastHoverKeyRef.current) {
          lastHoverKeyRef.current = key;
          onHoverRef.current(hit);
        }
      }

      const cardMap = sourceCardRefs?.current;
      // A source with zero extracted entities and zero links has nothing to
      // thread a filament to — buildAnchors puts a lone source's anchor at
      // world origin (0,0), and with an empty entity set fitToEntities
      // recenters the camera there too, so the filament used to draw a
      // stray line from the source card straight to screen-center.
      const hasGraphContent = brain.entities.length > 0 || brain.graphLinks.length > 0;
      // Filaments thread to entity-cluster centroids, so they only mean
      // anything while the entity layer is actually on screen — past the
      // schema crossfade those clusters aren't drawn at all and the threads
      // read as lines crossing the canvas toward nothing. Same treatment
      // drawSourceHulls gets inside draw() for the same reason.
      const filamentAlpha = computeInstanceAlpha(
        transformRef.current.k,
        typeFadeKMax,
        brain.typeNodes.length > 0,
        isSpotlightActive(spotlightRef.current),
      );
      if (cardMap && brain.sourceNames.length && hasGraphContent && filamentAlpha > 0.01) {
        const cardPositions: Record<string, { x: number; y: number }> = {};
        // Filaments follow the focus lens: a filtered-out source's entities
        // are hidden, so its thread to an empty territory read as stray
        // lines crossing the canvas from nowhere to nowhere.
        const focusSetsNow = focusSetsRef.current;
        const focusTypesNow = focusTypesRef.current;
        const filamentTargetsNow = filamentTargets(brain.entities, brain.anchors, focusTypesNow, brain.entityType);
        // sourceNames also includes dataset sources with zero extracted
        // entities (COG-6233) — skip those or the filament threads to a
        // fallback anchor with nothing real on the other end. Under an
        // active type lens, filamentTargetsNow additionally omits any source
        // whose entities exist but don't match the focused type (see its own
        // comment) — checking for that here too, not just namesWithEntitiesNow
        // (which is type-unaware), stops the same "thread to nothing" case.
        const namesWithEntitiesNow = namesWithEntitiesRef.current;
        const filamentNames = (focusSetsNow
          ? brain.sourceNames.filter((name) => focusSetsNow.has(name))
          : brain.sourceNames
        ).filter((name) => namesWithEntitiesNow.has(name) && filamentTargetsNow[name] !== undefined);
        filamentNames.forEach((name) => {
          const pos = cardScreenPosition(cardMap, name, canvasRect);
          if (pos) cardPositions[name] = pos;
        });
        drawFilaments(ctx, cardPositions, filamentTargetsNow, transformRef.current, now, filamentAlpha);
      }

      ctx.translate(transformRef.current.x, transformRef.current.y);
      ctx.scale(transformRef.current.k, transformRef.current.k);
      draw(ctx, {
        transform: transformRef.current,
        level: plumbingRef.current ? 3 : levelRef.current,
        entities: brain.entities,
        typeNodes: brain.typeNodes,
        typeLinks: brain.typeLinks,
        semanticLinks: brain.graphLinks,
        docLinks: brain.docLinks,
        byId: brain.byId,
        encoding,
        sourceNames: brain.sourceNames,
        importanceMax: brain.importanceMax,
        newbornAt,
        hoveredId: hoveredIdRef.current,
        selectedId: selectedIdRef.current,
        spotlight: spotlightRef.current,
        focusSets: focusSetsRef.current,
        focusTypes: focusTypesRef.current,
        entityType: brain.entityType,
        reducedMotion,
        pathIds: pathIdsRef.current ?? EMPTY_PATH_IDS,
        pathEdgeKeys: pathEdgeKeysRef.current ?? EMPTY_PATH_EDGE_KEYS,
        plumbingNodes: brain.plumbingNodes,
        plumbingEntityId: brain.plumbingEntityId,
        typeFadeKMax,
        importanceCut: brain.importanceCut,
        connectedIds: brain.connectedIds,
      }, now, visibleEntityIdsRef.current);
      ctx.restore();
      ctx.save();
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
      // draw() above just repopulated visibleEntityIdsRef for this exact
      // frame — filtering to it here keeps the minimap's dots and its own
      // world-bounds projection scoped to whatever's currently shown, so
      // panel filters (a source, a focus lens) aren't contradicted by a
      // minimap still tracking the whole unfiltered graph.
      const minimapEntities = brain.entities.filter((n) => visibleEntityIdsRef.current.has(n.id));
      drawMinimap(ctx, minimapEntities, encoding, brain.entityType, transformRef.current, width, height);
      ctx.restore();
      rafRef.current = requestAnimationFrame(tick);
    };
    rafRef.current = requestAnimationFrame(tick);
    return () => {
      if (rafRef.current !== null) cancelAnimationFrame(rafRef.current);
    };
  }, [
    // selectedId/spotlight/focusSets/focusTypes/answeredIds/pathIds/pathEdgeKeys/
    // activeDatasetId are deliberately NOT here — they're read through the
    // refs synced above, so this persistent RAF loop survives their changes
    // instead of being torn down and rebuilt on every one (COG-6233; see
    // this component's own header comment on why refs exist).
    brain, encoding, transformRef, levelRef, plumbingRef, dpr, width, height, newbornAt,
    reducedMotion, sourceCardRefs,
  ]);

  const handleMouseMove = useCallback(
    (ev: MouseEvent<HTMLCanvasElement>) => {
      // The actual hit test runs in the RAF tick above (every frame, off
      // this same position) so a still cursor stays in sync with a moving
      // entity — this handler only records where the cursor is and reports
      // the tooltip's screen position, which is cursor-anchored and needs
      // no re-test of its own.
      lastMouseRef.current = { x: ev.nativeEvent.offsetX, y: ev.nativeEvent.offsetY };
      onHoverMove?.(ev.nativeEvent.offsetX, ev.nativeEvent.offsetY, width);
    },
    [onHoverMove, width],
  );

  const handleClick = useCallback(
    (ev: MouseEvent<HTMLCanvasElement>) => {
      // Same filtered set drawMinimap projects from, so a click lands where
      // the panel's dots visually are, not where the unfiltered graph would
      // have projected them.
      const minimapEntities = brain.entities.filter((n) => visibleEntityIdsRef.current.has(n.id));
      const target = minimapWorldPoint(ev.nativeEvent.offsetX, ev.nativeEvent.offsetY, minimapEntities, width, height);
      if (target) {
        centerOnWorld(target.x, target.y, width, height);
        return;
      }
      const hit = hitTestScene(
        ev.nativeEvent.offsetX,
        ev.nativeEvent.offsetY,
        transformRef.current,
        brain.typeNodes,
        brain.entities.filter((n) => visibleEntityIdsRef.current.has(n.id)),
        isSpotlightActive(spotlight),
        undefined,
        typeFadeKMaxRef.current,
      );
      if (hit?.kind === "entity") {
        onSelectEntity(hit.node, ev.shiftKey);
        return;
      }
      onBackgroundClick();
    },
    [transformRef, brain, spotlight, onSelectEntity, onBackgroundClick, centerOnWorld, width, height],
  );

  return (
    // overscroll-none: without it, a trackpad zoom/pan gesture's leftover
    // horizontal delta (d3-zoom consumes the wheel event for zooming, but
    // that doesn't stop the browser's own edge-overscroll tracking) bubbles
    // to the document — after a few zoom in/out cycles it accumulates
    // enough to trigger the browser's native swipe-back navigation, kicking
    // the user out of Business entirely to whatever page they visited before.
    <div ref={containerRef} className="bv-canvas-layer absolute inset-0 overscroll-none">
      <canvas
        ref={canvasRef}
        className="absolute inset-0 cursor-grab overscroll-none"
        onMouseMove={handleMouseMove}
        onClick={handleClick}
        onMouseLeave={() => {
          lastMouseRef.current = null;
          hoveredIdRef.current = null;
          lastHoverKeyRef.current = null;
          onHover(null);
        }}
      />
    </div>
  );
});

export default BusinessCanvas;
