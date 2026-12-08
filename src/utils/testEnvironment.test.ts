describe('JSDOM computed styles', () => {
  it('preserves computed styles for regular elements', () => {
    const element = document.createElement('div');
    element.style.width = '120px';
    document.body.appendChild(element);

    try {
      expect(window.getComputedStyle(element).width).toBe('120px');
    } finally {
      element.remove();
    }
  });

  it('handles scrollbar measurements without logging unsupported pseudo-element errors', () => {
    const element = document.createElement('div');
    document.body.appendChild(element);
    const consoleError = jest.spyOn(console, 'error');

    try {
      expect(window.getComputedStyle(element, '::-webkit-scrollbar').width).toBe(
        window.getComputedStyle(element).width
      );
      expect(consoleError).not.toHaveBeenCalled();
    } finally {
      consoleError.mockRestore();
      element.remove();
    }
  });
});
