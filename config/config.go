package config

// Config is the user-facing configuration type declared in a project's
// gothic.config.go file. It mirrors the internal cli.Config that the AST parser
// produces, but lives here so user projects can reference it via the public
// gothicframework/core/config package without importing CLI internals.
//
// GoModuleName is intentionally absent: it is read from go.mod at runtime.
type Config struct {
	ProjectName    string
	TofuBinaryPath string
	DockerfilePath string
	WasmBinary     string
	// WasmTinyGoVersion overrides the managed TinyGo version the CLI downloads to
	// compile page WASM. A value in the ‹base›-gothic.‹n› form (e.g.
	// "0.41.1-gothic.1") routes the download to Gothic's TinyGo fork and, via the
	// CLI's toolchain capability profile, selects the matching wasm_exec runtime.
	// Empty uses the bundled default. See cli/docs/patched-tinygo-channel.md.
	WasmTinyGoVersion string
	TailwindBinary    string
	OptimizeImages    OptimizeImagesConfig
	// Runtime is the routing/caching configuration the generated main.go hands to
	// gothicServer.Middleware. It is read at runtime (not by the CLI's config
	// parser), and its zero value is the default behavior, so it may be omitted.
	Runtime RuntimeConfig
	Deploy  *DeployConfig
}

// OptimizeImagesConfig controls image optimization defaults.
type OptimizeImagesConfig struct {
	// LowResolutionRate is the percentage (of the original width/height) used for
	// the small blurred placeholder variant. Defaults to 20 when <= 0.
	LowResolutionRate int
	// Quality is the encode quality (1–100) applied to the full-size "original"
	// variant for lossy formats (JPEG and WebP). Lower means a smaller file. It
	// exists to stop `gothic optimize-images` from emitting a near-lossless
	// original that balloons a detailed image to several MB. Defaults to 80 when
	// <= 0; values are clamped to [1,100]. It does not affect PNG (lossless).
	Quality int
}

// Provider selects a cloud a deploy can talk to. AWS and GCP exist; the enum
// grows append-only (reordering breaks generated code).
type Provider int

// AssetsVersionEnv is the container variable the deploy injects with a value
// unique to the build (the GCP deploy stamps it on every deploy). When it is
// set, the layout and the page-wasm bootstrap append ?v=<value> to /public/*
// asset URLs — the browser treats a changed tag as a new resource, so a
// redeploy shows on a plain reload — and the router serves page HTML with a
// browser-revalidating Cache-Control (the fresh HTML is what carries the new
// stamped URLs). Targets that never inject it keep their legacy URLs and
// cache headers unchanged.
const AssetsVersionEnv = "GOTHIC_ASSETS_VERSION"

const (
	// AWS is the zero value, so a DeployConfig that omits Target deploys to AWS.
	AWS Provider = iota
	// GCP is Google Cloud Platform: Cloud Run, Artifact Registry and GCS.
	GCP Provider = iota
	// Binary is the self-hosting target: the deploy builds the server binary
	// and prints the hosting instructions (no cloud is touched). Every cache
	// strategy is allowed here, it is your own server: REDIS points at your
	// own instance through CacheConfig.RedisURL, and ServeStaticFiles decides
	// whether the public files ride inside the binary (EMBEDDED) or travel as
	// the ./public folder next to it (DISK).
	Binary Provider = iota
)

// DeployConfig selects the active deploy cloud (the Target) and holds the
// per-provider settings. All cloud-specific settings live under Providers, so
// additional clouds can be added under Providers without reshaping the
// top-level Deploy block.
type DeployConfig struct {
	// Target chooses which cloud the deploy talks to: the ACTIVE cloud of this
	// stack (gothic.GCP, gothic.AWS). Defaults to AWS. The Target's own block
	// must be declared under Providers; pointing Target at a cloud with no
	// declared block fails the config load with an error naming both fields.
	// Declare more than one cloud under Providers and switch Target between
	// them to deploy the same app to different clouds.
	Target Provider
	// Providers holds the declared cloud menus: the deploy settings of every
	// cloud this project knows how to deploy to. Only the block the Target
	// names is read and validated by a deploy.
	Providers Providers
}

// Providers groups the per-provider deploy settings. Only AWS exists in v3;
// future providers (e.g. GCP, Azure) are added here as additional value fields.
type Providers struct {
	AWS AWSProvider
	// GCP holds the Google Cloud Platform deploy settings.
	GCP GCPProvider
}

// AWSProvider holds the AWS-specific deploy settings and per-stage configuration.
type AWSProvider struct {
	ServerMemory  int
	ServerTimeout int
	Region        string
	Profile       string
	Stages        map[string]Stage
	// CDN tunes how the CloudFront distribution caches and forwards the dynamic
	// (server) requests: which query params, cookies, and request headers reach your
	// app and vary its cache. Its zero value keeps ALL query params (so ?lang=PT and
	// ?lang=ENG render and cache independently) and forwards no cookies or headers —
	// the safe default for a Lambda Function URL behind Origin Access Control. Set
	// each field with the gothic.Allow* builders. See CDNConfig (config/cdn.go).
	CDN CDNConfig
}

// Stage is the per-stage configuration declared inside Deploy.Providers.AWS.Stages.
//
// HostedZoneId, CustomDomain, CertificateArn and WafArn are source-aware EnvValues
// (built with gothic.Env / gothic.SSMParam / gothic.SecretsManager) exactly like
// ENV entries, so a domain or an ARN can be pulled from SSM Parameter Store or
// Secrets Manager at deploy time instead of being committed in plain text. Use
// gothic.Env("literal") for a plain value.
type Stage struct {
	HostedZoneId   EnvValue
	CustomDomain   EnvValue
	CertificateArn EnvValue
	WafArn         EnvValue
	ENV            map[string]EnvValue
}
