"use client";

import type { SceneHit } from "../canvas/businessHitTest";
import { setsOf } from "../computeBrainState";

interface HoverTooltipProps {
  hit: SceneHit;
  docCount: number;
  // How many semantic links touch this entity — a quick "how important is
  // this to the model" read, new in this port alongside docCount.
  connectionCount: number;
  x: number;
  y: number;
  // Same coordinate space as x/y (the positioning container, not the
  // viewport) — clamping against window.innerWidth here would reintroduce
  // the same offset bug x/y themselves were fixed for.
  containerWidth: number;
}

export default function HoverTooltip({ hit, docCount, connectionCount, x, y, containerWidth }: HoverTooltipProps) {
  if (!hit) return null;
  const maxLeft = containerWidth > 0 ? containerWidth - 260 : x + 14;
  const style = { left: Math.min(x + 14, maxLeft), top: y + 14 };
  const className = "absolute z-10 max-w-[240px] rounded-[10px] border border-[#2A3652] bg-[#1A2438] px-2.5 py-2 text-[11px] pointer-events-none";

  const entity = hit.node;
  const sets = setsOf(entity);
  const displayName = String(entity.name ?? "");
  return (
    <div className={className} style={style}>
      <b className="text-[#E9EEF6]">{displayName}</b>
      <br />
      <span className="text-[#7E8CA6]">
        {entity.type || ""}
        {sets.length ? ` · from ${sets.join(", ")}` : ""}
        {docCount ? ` · seen in ${docCount} places` : ""}
        {connectionCount ? ` · ${connectionCount} connection${connectionCount === 1 ? "" : "s"}` : ""}
      </span>
    </div>
  );
}
