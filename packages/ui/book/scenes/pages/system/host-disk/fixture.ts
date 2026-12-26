// Readings of 25 December 2026, 18:00 UTC; the trend is invented.
export type DiskStudy = {
  host: string; total: number; trend: number[]; kinds: [string, number][]; projects: [string, number, number][];
  freed: [string, number][]; cache: number; other: number; kept: [string, string, number][];
};
export const mac: DiskStudy = {
  host: 'owner-mac', total: 7.42e9, trend: [9.8, 10.4, 11.2, 12.9, 12.1, 13.6, 12.7, 11.9, 10.6, 9.4, 8.2, 7.4],
  kinds: [['Worktrees · 21', 2.36e9], ['Journal', 1.15e9], ['Releases and CLIs', 2.15e9], ['Other sessions · 1', 1.76e9]],
  projects: [['cs', 3, 1.64e9], ['fleet', 12, 0.71e9], ['dam', 2, 6.0e6]],
  freed: [['Builds', 1.93e9], ['Old conversations', 1.21e9]], cache: 47.56e9, other: 1.566e12,
  kept: [
    ['Used in the last 2 days', 'checked again every hour', 46], ['Could not be checked', '', 39],
    ['Files that exist only there', '', 23], ['Made by the Claude app', '', 18], ['Unsaved changes', '', 10], ['Not merged', '', 8],
  ],
};
export const windows: DiskStudy = {
  host: 'windows', total: 14.37e9, trend: [21, 24, 26, 31, 28, 33, 30, 27, 22, 19, 16, 14.4],
  kinds: [['Worktrees · 33', 2.69e9], ['Journal', 7.30e9], ['Releases and CLIs', 2.87e9], ['Other sessions · 2', 1.51e9]],
  projects: [['fleet', 25, 2.69e9], ['fleet-canary', 6, 0.14e6]],
  freed: [['Builds', 81.47e9], ['Old conversations', 1.86e9], ['Other', 1.34e9]], cache: 4.93e9, other: 1.797e12, kept: [],
};
