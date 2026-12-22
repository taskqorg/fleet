// Run as fleet-render from the installed release: prints the runtime the host capture service signs into every receipt.
// The operator copies "runtime" into /etc/fleet-design-capture/capture.json and the coordinator's capture installation.
import { designerRuntime } from './capture-runtime.mjs';

try {
  const { runtime } = designerRuntime();
  console.log(JSON.stringify(runtime));
} catch (err) {
  console.error(err.message);
  process.exitCode = 1;
}
