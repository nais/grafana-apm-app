import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Tooltip } from '@grafana/ui';
import type { Edge } from '@xyflow/react';
import type { ServiceGraphEdge, ServiceGraphNode } from './ServiceGraph';
import { isCollapseId } from './graphUtils';

interface Hint {
  edge: ServiceGraphEdge;
  name: string;
  left: number;
  top: number;
}

export function useEdgeHints(input: ServiceGraphEdge[], nodes: ServiceGraphNode[]) {
  const wrapper = useRef<HTMLDivElement>(null);
  const [hover, setHover] = useState<Hint>();
  const [focus, setFocus] = useState<Hint>();
  const active = [hover, focus].find((hint) => hint && input.includes(hint.edge));
  const leaveTimer = useRef<number | undefined>(undefined);
  const cancelLeave = useCallback(() => {
    window.clearTimeout(leaveTimer.current);
  }, []);
  const leave = useCallback(() => {
    cancelLeave();
    // Allow the pointer to cross the gap between the edge and the portalled tooltip.
    leaveTimer.current = window.setTimeout(() => setHover(undefined), 350);
  }, [cancelLeave]);

  useEffect(() => cancelLeave, [cancelLeave]);

  const dismiss = useCallback(() => {
    cancelLeave();
    setHover(undefined);
    setFocus(undefined);
  }, [cancelLeave]);

  useEffect(() => {
    if (!active) {
      return;
    }
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') {
        dismiss();
      }
    };
    document.addEventListener('keydown', onKey);
    return () => document.removeEventListener('keydown', onKey);
  }, [active, dismiss]);

  // Keep the layout inputs stable as the pointer moves between edges.
  const edges = useMemo<Edge[]>(() => {
    const titles = new Map(nodes.map((n) => [n.id, n.title]));
    return input.map((edge) => {
      const { id, source, target, mainStat, secondaryStat } = edge;
      const stats = [mainStat, secondaryStat].filter(Boolean);
      if (!stats.length || isCollapseId(source) || isCollapseId(target)) {
        return { id, source, target };
      }
      const name = (titles.get(source) || source) + ' → ' + (titles.get(target) || target);
      function anchor(x: number, y: number) {
        const box = wrapper.current?.getBoundingClientRect();
        if (box) {
          return { edge, name, left: x - box.left, top: y - box.top };
        }
        return undefined;
      }
      return {
        id,
        source,
        target,
        ariaLabel: [name, ...stats].join(', '),
        domAttributes: {
          onMouseEnter: (event: React.MouseEvent<SVGGElement>) => {
            cancelLeave();
            setHover(anchor(event.clientX, event.clientY));
          },
          onMouseLeave: leave,
          onFocus: (event: React.FocusEvent<SVGGElement>) => {
            const rect = event.currentTarget.getBoundingClientRect();
            setFocus(anchor(rect.left + rect.width / 2, rect.top + rect.height / 2));
          },
          onBlur: () => setFocus(undefined),
        },
      };
    });
  }, [input, nodes, cancelLeave, leave]);

  const hint = active && (
    <div onMouseEnter={cancelLeave} onMouseLeave={leave}>
      <Tooltip
        interactive
        show
        placement="top"
        content={
          <div>
            <strong>{active.name}</strong>
            <div>{[active.edge.mainStat, active.edge.secondaryStat].filter(Boolean).join(' · ')}</div>
          </div>
        }
      >
        <span
          aria-hidden="true"
          style={{ position: 'absolute', left: active.left, top: active.top, pointerEvents: 'none' }}
        />
      </Tooltip>
    </div>
  );
  return { edges, wrapper, hint, dismiss };
}
