import React from 'react';
import { act, fireEvent, render, screen } from '@testing-library/react';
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

  it('shows fresh keyboard measurements even when a hovered edge was replaced', () => {
    const { rerender } = render(<Example input={[direct]} />);
    fireEvent.mouseEnter(screen.getByRole('group'));
    rerender(<Example input={[{ ...direct, mainStat: '8.5 req/s' }]} />);
    expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
    fireEvent.focus(screen.getByRole('group'));
    expect(screen.getByRole('tooltip')).toHaveTextContent('8.5 req/s');
  });

  describe('moving between the edge and its tooltip', () => {
    beforeEach(() => {
      jest.useFakeTimers();
    });
    afterEach(() => {
      jest.useRealTimers();
    });

    it('lets the pointer cross the gap, stay on the tooltip and leave it', () => {
      render(<Example input={[direct]} />);
      const edge = screen.getByRole('group');
      fireEvent.mouseEnter(edge);
      fireEvent.mouseLeave(edge);
      act(() => jest.advanceTimersByTime(150));
      fireEvent.mouseEnter(screen.getByRole('tooltip'));
      act(() => jest.advanceTimersByTime(1000));
      expect(screen.getByRole('tooltip')).toHaveTextContent('4.2 req/s');
      fireEvent.mouseLeave(screen.getByRole('tooltip'));
      act(() => jest.advanceTimersByTime(500));
      expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
    });

    it('cancels pending dismissal on another edge and respects Escape over the tooltip', () => {
      render(<Example input={[direct, { id: 'ba', source: 'b', target: 'a', mainStat: '1 req/s' }]} />);
      const [a, b] = screen.getAllByRole('group');
      fireEvent.mouseEnter(a);
      fireEvent.mouseLeave(a);
      fireEvent.mouseEnter(b);
      act(() => jest.advanceTimersByTime(500));
      const tooltip = screen.getByRole('tooltip');
      expect(tooltip).toHaveTextContent('Payments → Checkout');
      fireEvent.mouseLeave(b);
      fireEvent.mouseEnter(tooltip);
      fireEvent.keyDown(document, { key: 'Escape' });
      expect(screen.queryByRole('tooltip')).not.toBeInTheDocument();
    });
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
