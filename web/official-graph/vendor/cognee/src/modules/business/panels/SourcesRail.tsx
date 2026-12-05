"use client";

import { sourceLabel, sourceTooltipLabel } from "../computeBrainState";
import type { BrainState } from "../sceneTypes";
import type { ColorEncoding } from "../colorEncoding";

type SourcesBrainState = Pick<
  BrainState,
  "sourceNames" | "setEntityCount" | "setDocCount" | "setMemberCount"
>;

// Above this many sources, a full card per source (name, color bar,
// entities/items line) stops fitting the panel without endless scrolling —
// and every card gets a permanent filament thread to the canvas (see
// businessFilaments.ts), so a long tail of low-content sources means a long
// tail of threads crossing the scene for content nobody's looking at. Past
// the limit, only the most substantial sources (by entity count) keep a
// full card; the rest collapse into small color+count chips with no card
// ref (drawFilaments only knows about registered cards, so an unregistered
// chip simply never threads a line) and no name shown at rest — the color
// already matches the same source's territory in the graph, and the full
// name is one hover away via the same Tooltip the cards use.
const TOP_SOURCE_CARD_LIMIT = 8;

interface SourcesRailProps {
  brainState: SourcesBrainState | null;
  encoding: ColorEncoding;
  focusSets: Set<string> | null;
  onToggleFocus: (name: string) => void;
  registerCardRef: (name: string, el: HTMLElement | null) => void;
}

interface SourceCardProps {
  name: string;
  brainState: SourcesBrainState;
  encoding: ColorEncoding;
  focused: boolean;
  dimmed: boolean;
  registerCardRef: (name: string, el: HTMLElement | null) => void;
  onToggleFocus: (name: string) => void;
}

function SourceCard({
  name, brainState, encoding, focused, dimmed, registerCardRef, onToggleFocus,
}: SourceCardProps) {
  const entities = brainState.setEntityCount[name] ?? 0;
  const docs = brainState.setDocCount[name] ?? 0;
  const members = brainState.setMemberCount[name] ?? 0;
  return (
    <button
      ref={(el) => registerCardRef(name, el)}
      type="button"
      onClick={() => onToggleFocus(name)}
      className={`bv-motion relative w-full min-w-0 cursor-pointer overflow-hidden rounded-[10px] border p-2.5 pl-3.5 text-left text-xs transition-[transform,opacity,border-color] duration-500 hover:-translate-y-0.5 ${
        focused ? "border-[#E9EEF6]" : "border-[#2A3652]"
      } bg-[#1A2438] ${dimmed ? "opacity-25" : ""}`}
    >
      <span
        className="absolute left-0 top-2 bottom-2 w-[3px] rounded"
        style={{ background: encoding.sourceColor(name) }}
      />
      <div className="truncate font-semibold text-[#E9EEF6]" title={sourceTooltipLabel(name)}>{sourceLabel(name)}</div>
      <div
        className="truncate text-[11px] text-[#7E8CA6]"
        title="entities = concepts extracted from this source; items = source documents/records ingested"
      >
        {entities
          ? `${entities} entities · ${docs} item${docs === 1 ? "" : "s"}`
          : members
            ? `${members} item${members === 1 ? "" : "s"}`
            : "weaving…"}
      </div>
    </button>
  );
}

interface SourceChipProps {
  name: string;
  count: number;
  color: string;
  focused: boolean;
  dimmed: boolean;
  onToggleFocus: (name: string) => void;
}

function SourceChip({ name, count, color, focused, dimmed, onToggleFocus }: SourceChipProps) {
  return (
    <button
      type="button"
      onClick={() => onToggleFocus(name)}
      title={sourceTooltipLabel(name)}
      aria-label={sourceLabel(name)}
      className={`bv-motion flex h-6 min-w-[24px] items-center justify-center gap-1 rounded-full border px-1.5 text-[10px] text-[#E9EEF6] transition-[transform,opacity,border-color] duration-500 hover:-translate-y-0.5 ${
        focused ? "border-[#E9EEF6]" : "border-[#2A3652]"
      } bg-[#1A2438] ${dimmed ? "opacity-25" : ""}`}
    >
      <span className="h-2 w-2 shrink-0 rounded-full" style={{ background: color }} />
      {count > 0 && count}
    </button>
  );
}

export default function SourcesRail({
  brainState, encoding, focusSets, onToggleFocus, registerCardRef,
}: SourcesRailProps) {
  if (!brainState || !brainState.sourceNames.length) return null;
  const { sourceNames } = brainState;

  const overflowing = sourceNames.length > TOP_SOURCE_CARD_LIMIT;
  const ranked = overflowing
    ? [...sourceNames].sort((a, b) => (brainState.setEntityCount[b] ?? 0) - (brainState.setEntityCount[a] ?? 0))
    : sourceNames;
  const cardNames = overflowing ? ranked.slice(0, TOP_SOURCE_CARD_LIMIT) : ranked;
  const chipNames = overflowing ? ranked.slice(TOP_SOURCE_CARD_LIMIT) : [];

  return (
    <div className="p-2.5">
      <div className="px-1 text-[10px] uppercase tracking-widest text-[#7E8CA6]">sources</div>
      <div className="mt-2 flex flex-col gap-2">
        {cardNames.map((name) => (
          <SourceCard
            key={name}
            name={name}
            brainState={brainState}
            encoding={encoding}
            focused={focusSets?.has(name) ?? false}
            dimmed={focusSets ? !focusSets.has(name) : false}
            registerCardRef={registerCardRef}
            onToggleFocus={onToggleFocus}
          />
        ))}
      </div>
      {chipNames.length > 0 && (
        <div className="mt-2 flex flex-wrap gap-1.5 px-1">
          {chipNames.map((name) => (
            <SourceChip
              key={name}
              name={name}
              count={brainState.setEntityCount[name] ?? 0}
              color={encoding.sourceColor(name)}
              focused={focusSets?.has(name) ?? false}
              dimmed={focusSets ? !focusSets.has(name) : false}
              onToggleFocus={onToggleFocus}
            />
          ))}
        </div>
      )}
    </div>
  );
}
