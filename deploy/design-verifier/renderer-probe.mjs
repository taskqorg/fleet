// Run as fleet-render. This probe neither loads nor needs credentials.
import { designerRuntime } from './capture-runtime.mjs';

try {
  const { run, runtime } = designerRuntime();
  const probe = JSON.parse(await run('render', ['--probe'], undefined, 1024, 25_000));
  if (probe.chromium !== runtime.chromium || probe.node !== runtime.node)
    throw new Error('Isolated Chromium or Node did not match the release pin');
  console.log(JSON.stringify({ renderer: 'ready', runtime }));
} catch (err) {
  console.error(JSON.stringify({ renderer: 'unknown', reason: err.message }));
  process.exitCode = 1;
}
