import { describe, expect, it } from 'vitest';
import { render, screen } from '@testing-library/react';
import { App } from './App';

describe('App smoke test (Issue #1)', () => {
  it('renders tinyHarness brand header', () => {
    render(<App />);
    expect(screen.getByText(/tinyHarness/i)).toBeInTheDocument();
  });
});
