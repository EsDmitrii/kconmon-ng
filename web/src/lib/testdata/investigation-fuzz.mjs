// One line per spec from FuzzInvestigationSources. Load the production TS
// once per worker, without listening on a port or watching the checkout.
import { createInterface } from "node:readline";
import { createServer } from "vite";

const vite = await createServer({
  configFile: false,
  server: { middlewareMode: true, hmr: false, watch: null },
  optimizeDeps: { noDiscovery: true },
  resolve: { alias: { "@": process.cwd() + "/src" } },
});
try {
  const { episodeEnds, traceTouchesScope } = await vite.ssrLoadModule("/src/lib/investigation-sources.ts");
  for await (const line of createInterface({ input: process.stdin })) {
    const { spec, name } = JSON.parse(line);
    const ends = episodeEnds(spec);
    const matches = traceTouchesScope(spec, { kind: "node", a: name, b: "" });
    const legacy = traceTouchesScope({ ...spec, Episode: undefined }, { kind: "node", a: name, b: "" });
    console.log(JSON.stringify({ ...ends, matches, legacy }));
  }
} finally {
  await vite.close();
}
