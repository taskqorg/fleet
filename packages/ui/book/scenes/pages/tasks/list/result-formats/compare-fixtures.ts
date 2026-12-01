import { comparisonBytes } from './comparison-bytes.ts';

export const resultImages = [
  { key: 'compact', label: 'Compact rows', code: 'R-DEMO-221', name: 'compact-rows.png', alt: 'Dark task catalogue with three compact single-line rows',
    content: 'compact', src: 'data:image/png;base64,' + comparisonBytes.compact },
  { key: 'roomier', label: 'Roomier rows', code: 'R-DEMO-222', name: 'roomier-rows.png', alt: 'Dark task catalogue with three spacious two-line rows',
    content: 'roomier', src: 'data:image/png;base64,' + comparisonBytes.roomier },
  { key: 'copy', label: 'Compact copy', code: 'R-DEMO-223', name: 'compact-copy.png', alt: 'Dark task catalogue with three compact single-line rows',
    content: 'compact', src: 'data:image/png;base64,' + comparisonBytes.compact },
] as const;

export const comparisonModes = ['choose', 'different', 'same', 'missing', 'denied'] as const;
export type ComparisonMode = typeof comparisonModes[number];
export const comparisonHref = (mode: ComparisonMode) => '#/projects/FLT/results/R-FLT-8160?compare=' + mode + '&pilot=context';
export const pdfBytes = comparisonBytes.pdf;
