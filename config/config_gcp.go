package config

// GCPServing selects a serving profile for the GCP stack: how the site and its
// static assets are served, and which fixed costs the profile carries. Only
// GCP services are ever provisioned: the stack is built by OpenTofu against
// the target cloud, and no third-party cache or storage is wired in.
type GCPServing int

const (
	// GCPCloudRunBasic (default): the basic profile. The Cloud Run container
	// serves ./public itself; there is no GCS bucket, no load balancer and no
	// fixed monthly cost. The cache is per-instance memory (gothic.IN_MEMORY):
	// every instance the platform scales up starts with an empty cache and
	// re-renders on its own, and a deploy replaces all instances at once. With
	// or without a CustomDomain per stage (a stage without one serves at its
	// run.app URL). Choose GCPCDNWithLoadBalancer for production-grade caching.
	GCPCloudRunBasic GCPServing = iota
	// GCPCDNWithLoadBalancer (the professional mode): an external Application
	// Load Balancer fronts the Cloud Run service with Google Cloud CDN (edge
	// caching) and real cache invalidation at the end of every deploy. Assets
	// live in a private GCS bucket the app itself streams on /public/* (a
	// least-privilege credential is created by OpenTofu; the bucket is never
	// public). REQUIRES CustomDomain on EVERY stage (the managed certificate
	// needs a domain). Fixed cost: about US$ 18.25/month for the forwarding
	// rule plus US$ 0.008 per GiB of cache-fill processing.
	GCPCDNWithLoadBalancer
)

// GCPProvider holds the Google Cloud Platform deploy settings and per-stage
// configuration. GCP uses ADC (Application Default Credentials) + gcloud CLI for
// auth: ADC (Application Default Credentials) + gcloud CLI, no profile field.
// Project is the GCP project ID every resource belongs
// to; Region is a required GCP region.
type GCPProvider struct {
	// Project is the GCP project ID the stack deploys into (e.g. "my-app-prod").
	// It scopes the Cloud Run service, the Artifact Registry repository, the GCS
	// buckets, and the image push URL (<region>-docker.pkg.dev/<project>/...).
	Project string
	// Region is the GCP region (e.g. "southamerica-east1"). Required.
	Region string
	// DNSZone is the name of a PRE-EXISTING Cloud DNS managed zone (in the GCP
	// project) the stack may write records into (e.g. "bestlocalai-deals"), the
	// GCP equivalent of the AWS HostedZoneId path. The zone belongs to the
	// user: the stack never creates a zone and never touches nameservers. When
	// it is set and the stage declares a CustomDomain, the deploy writes (and
	// on delete destroys) the record set that serves the domain: the load
	// balancer's reserved IP on the CDN profile, or the Cloud Run apex A/AAAA
	// records or the ghs.googlehosted.com CNAME on the basic profile (apex vs
	// subdomain is told against the zone's real dns_name). Leave it empty when
	// DNS lives outside Cloud DNS: the stack then writes no records at all and
	// the stage outputs tell what to point where.
	DNSZone string
	// Serving selects the serving profile (GCPCloudRunBasic, the zero value, or
	// GCPCDNWithLoadBalancer). It decides whether a load balancer, a private
	// GCS asset bucket and edge caching exist at all, and carries the fixed
	// costs of its profile.
	Serving GCPServing
	// ServerMemory is the container's memory limit in MiB. The zero value is
	// the platform minimum (512 MiB): the deploy writes the limit explicitly
	// either way, so the stack never inherits a silent platform default.
	ServerMemory int
	// ServerCPUs is the container's vCPU limit. The zero value is the platform
	// minimum (1 vCPU), written explicitly like the memory limit. Cloud Run
	// ties bigger CPU tiers to bigger memory tiers, so raise both together.
	ServerCPUs int
	// ServerTimeout is the per-request timeout in seconds. The zero value is
	// the platform minimum default (60 s), written explicitly.
	ServerTimeout int
	// Stages holds the per-stage configuration, keyed by stage name.
	Stages map[string]GCPStage
	// CDN tunes how Google Cloud CDN / load-balancer caching behaves for the
	// dynamic (Cloud Run) requests. Its zero value mirrors the AWS default: all
	// query params, no cookies, no headers. See CDNConfig (config/cdn.go).
	CDN CDNConfig
}

// GCPStage mirrors AWSProvider.Stage for GCP: custom domain and ENV values.
//
// CustomDomain and every ENV entry are EnvValues. An ENV entry accepts a raw
// gothic.Env("literal") value or gothic.SecretsManager("secret-name"), which
// names a GCP Secret Manager secret in the deploy project: Cloud Run reads the
// latest version at runtime through a secret reference, so the value never
// enters gothic.config.go or the OpenTofu state, and the deploy grants the
// runtime service account roles/secretmanager.secretAccessor on the secret.
// Pass the secret name only; a path, a version and .Get are AWS forms and fail
// loudly. gothic.SSMParam is AWS-only and also fails loudly. CustomDomain
// accepts a raw gothic.Env("domain") value only: the Cloud Run domain mapping
// has no secret reference.
//
// GCP has no CertificateArn / WafArn equivalents to wire here: a Cloud Run
// domain mapping provisions the Google-managed TLS certificate automatically
// (after the domain is verified with gcloud), and Cloud Armor security
// policies are attached via user infra/ files. The DNS side IS wired:
// GCPProvider.DNSZone names a pre-existing Cloud DNS zone the stack writes
// the domain's records into; without it the stage outputs carry the records
// to create by hand.
type GCPStage struct {
	CustomDomain EnvValue
	ENV          map[string]EnvValue
}
