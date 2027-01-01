import React from 'react';
import { fireEvent, render, screen } from '@testing-library/react';
import type { ServiceGraphEdge } from './ServiceGraph';
import { useEdgeHints } from './useEdgeHints';
import { DORMANT_TARGETS_ID } from './graphUtils';

const nodes = [
  { id: 'a', title: 'Checkout', errorRate: 0.13 },
  { id: 'b', title: 'Payments', errorRate: 0.5 },
];
const direct = { id: 'ab', source: 'a', target: 'b', mainStat: '4.2 req/s', secondaryStat: 'P95: 37ms' };

function Example({ input }: { input: ServiceGraphEdge[] }) {
  const { wrapper, edges, hint, dismiss } = useEdgeHints(input, nodes);
  return (
    <div ref={wrapper}>
      <svg>
        {edges.map((e) => (
          <g key={e.id} role="group" aria-label={e.ariaLabel || 'link'} tabIndex={0} {...e.domAttributes} />
        ))}
      </svg>
      <button onClick={dismiss}>Pan</button>
      {hint}
    </div>
  );
}

describe('service graph measurements', () => {
  it('describes the direction and actual edge measurements on hover or keyboard focus', () => {
    render(<Example input={[direct]} />);
    const edge = screen.getByRole('group', { name: 'Checkout → Payments, 4.2 req/s, P95: 37ms' });
    fireEvent.mouseEnter(edge, { clientX: 35, clientY: 42 });
    expect(screen.getByRole('tooltip')).toHaveTextContent('4.2 req/s · P95: 37ms');
    fireEvent.mouseLeave(edge);
    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
    fireEvent.focus(edge);
    expect(screen.getByRole('tooltip')).toHaveTextContent('Checkout → Payments');
    fireEvent.keyDown(edge, { key: 'Escape' });
    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
  });

  it('keeps a rounded zero, omits missing latency and drops an obsolete hint on refresh', () => {
    const { rerender } = render(<Example input={[{ ...direct, mainStat: '0.0 req/s', secondaryStat: '' }]} />);
    fireEvent.focus(screen.getByRole('group'));
    expect(screen.getByRole('tooltip')).toHaveTextContent('0.0 req/s');
    expect(screen.getByRole('tooltip')).not.toHaveTextContent('P95');
    rerender(<Example input={[direct]} />);
    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
    fireEvent.focus(screen.getByRole('group'));
    fireEvent.click(screen.getByText('Pan'));
    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
  });

  it.each([
    { ...direct, mainStat: undefined, secondaryStat: undefined },
    { ...direct, target: DORMANT_TARGETS_ID },
  ])('leaves an unmeasured or synthetic edge alone', (edge) => {
    render(<Example input={[edge]} />);
    const group = screen.getByRole('group', { name: 'link' });
    fireEvent.focus(group);
    fireEvent.mouseEnter(group);
    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
  });
});
