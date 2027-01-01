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
  const active = hover ?? focus;
  const dismiss = useCallback(() => {
    setHover(undefined);
    setFocus(undefined);
  }, []);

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
          onMouseEnter: (event: React.MouseEvent<SVGGElement>) => setHover(anchor(event.clientX, event.clientY)),
          onMouseLeave: () => setHover(undefined),
          onFocus: (event: React.FocusEvent<SVGGElement>) => {
            const rect = event.currentTarget.getBoundingClientRect();
            setFocus(anchor(rect.left + rect.width / 2, rect.top + rect.height / 2));
          },
          onBlur: () => setFocus(undefined),
        },
      };
    });
  }, [input, nodes]);

  const hint = active && input.includes(active.edge) && (
    <Tooltip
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
  );
  return { edges, wrapper, hint, dismiss };
}
