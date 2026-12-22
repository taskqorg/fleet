// The one list of Chromium flags that decide pixels: every launch that takes an original or checks one passes it.
// go/executor/project_browser.cjs is embedded in the executor and cannot import this file, so it repeats the list:
// change both together.
export const pixelFlags = [
  // A repaint of only the changed rectangles leaves other edge pixels than a full one, and which one a capture sees
  // depends on when the replies arrive (T-FLT-1242).
  '--disable-partial-raster',
];
