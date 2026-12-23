package contract

// BrowserNotGranted is the executor's refusal of a run that needs the browser for a project no grant names. Trying
// again cannot change it: the owner adds the grant.
const BrowserNotGranted = "browser-project-not-granted"

// ReadinessCheckBrowserGrant is the host readiness check (HostReadinessEntry.Check) of a project's browser grant.
const ReadinessCheckBrowserGrant = "browser-grant"
