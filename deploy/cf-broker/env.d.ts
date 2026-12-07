// Bindings seen by tests through `import { env } from "cloudflare:test"`.
type BrokerEnv = import("./src/config").Env;

declare namespace Cloudflare {
  interface Env extends BrokerEnv {}
}
