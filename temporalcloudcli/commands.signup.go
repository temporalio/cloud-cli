package temporalcloudcli

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"

	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/temporalio/cloud-cli/internal/onboarding"
	onboardingservice "github.com/temporalio/cloud-cli/internal/onboardingservice/v1"
	"github.com/temporalio/cloud-cli/temporalcloudcli/internal/printer"
)

// initCommand hides the command from help while it is in development.
func (c *CloudSignupCommand) initCommand(*CommandContext) {
	c.Command.Hidden = true
}

func (c *CloudSignupCommand) run(cctx *CommandContext, _ []string) error {
	oauthConfig, err := newOAuthClientConfig(c.Domain, c.ClientId, c.RedirectUrl)
	if err != nil {
		return fmt.Errorf("failed to generate OAuth client config: %w", err)
	}

	if c.LoginMethod.Value == "" && !c.Resume {
		// Stderr, so JSON on stdout stays parseable and agents still see the hint.
		fmt.Fprintln(cctx.Options.Stderr,
			"No --login-method set: choose one in the browser, or pass --login-method google|microsoft|password.")
	}
	token, err := c.login(cctx, oauthConfig, c.authorizeParams())
	if err != nil {
		return fmt.Errorf("failed to login: %w", err)
	}

	conn, err := c.dialOnboarding(oauthConfig.TokenSource(cctx, token))
	if err != nil {
		return err
	}
	defer conn.Close()

	client := onboardingservice.NewOnboardingServiceClient(conn)
	req := &onboardingservice.GetOrCreateCLIOnboardingStateRequest{}
	_, err = onboarding.Wait(cctx, client, req, onboarding.DefaultPollConfig, func(step onboardingservice.StepType) {
		// The first poll after the server starts the signup can come back without a step yet.
		if !cctx.JSONOutput && step != onboardingservice.StepType_STEP_TYPE_UNSPECIFIED {
			cctx.Printer.Printlnf("%s...", stepDescription(step))
		}
	})
	result, err := signupResultFor(err)
	if err != nil {
		return err
	}

	if cctx.JSONOutput {
		return cctx.Printer.PrintStructured(result, printer.StructuredOptions{})
	}
	if result.Status == signupStatusExistingAccount {
		cctx.Printer.Println("You already have a Temporal Cloud account. Run `temporal cloud login` to sign in.")
	} else {
		cctx.Printer.Println("Your Temporal Cloud account is ready. Run `temporal cloud login` to sign in.")
	}
	return nil
}

// stepDescriptions describe the onboarding steps a signup waits on.
var stepDescriptions = map[onboardingservice.StepType]string{
	onboardingservice.StepType_STEP_TYPE_CUSTOMER_DETAILS_COLLECTION:     "Saving your details",
	onboardingservice.StepType_STEP_TYPE_WAIT_FOR_THROTTLE:               "Getting ready to create your account",
	onboardingservice.StepType_STEP_TYPE_WAIT_FOR_PAYMENT_PROVIDER_SETUP: "Setting up billing",
	onboardingservice.StepType_STEP_TYPE_PAYMENT_COLLECTION:              "Setting up billing",
	onboardingservice.StepType_STEP_TYPE_WAIT_FOR_ACCOUNT_CREATION:       "Creating your account",
}

// stepDescription returns a description of step, or a generic one for a step
// this CLI doesn't know.
func stepDescription(step onboardingservice.StepType) string {
	if desc, ok := stepDescriptions[step]; ok {
		return desc
	}
	return fmt.Sprintf("Waiting for your account (step: %s)", step)
}

// Values of signupResult.Status.
const (
	// signupStatusReady: the signup finished and the account is ready.
	signupStatusReady = "ready"
	// signupStatusExistingAccount: the user already had an account before this signup.
	signupStatusExistingAccount = "existing_account"
)

// signupResult is the outcome of signup, printed as JSON with -o json. It's
// the CLI's own shape, not the RPC response, so agents can tell a new account
// from an existing one.
type signupResult struct {
	Status string `json:"status"`
}

// login runs the browser login. Auth0 denies a new email + password user until
// they verify their email; signup is safe to rerun, so it asks them to do that,
// logging in to the account they just created.
func (c *CloudSignupCommand) login(cctx *CommandContext, config *oauth2.Config, authParams []oauth2.AuthCodeOption) (*oauth2.Token, error) {
	token, err := Login(cctx, config, !c.Parent.DisablePopUp, authParams...)
	var authErr *AuthorizationError
	if errors.As(err, &authErr) && authErr.IsEmailNotVerified() {
		rerun := "temporal cloud signup --login-method password --resume"
		if c.Email != "" {
			rerun += " --email " + c.Email
		}
		return nil, fmt.Errorf("verify your email using the link we sent you, then run `%s`", rerun)
	}
	return token, err
}

// authorizeParams returns the Auth0 authorize parameters for the signup login.
func (c *CloudSignupCommand) authorizeParams() []oauth2.AuthCodeOption {
	params := append([]oauth2.AuthCodeOption{oauth2.SetAuthURLParam("audience", c.Audience)},
		c.connectionAuthParams(c.LoginMethod.Value)...)
	if c.Email != "" {
		params = append(params, oauth2.SetAuthURLParam("login_hint", c.Email))
	}
	return params
}

// signupResultFor returns the signup result for the error onboarding.Wait
// returned, or the error to show the user. Wait returns once the signup is
// complete: the server reports a finished signup as user_already_exists, and
// refuses a user who had an account before with ALREADY_ONBOARDED.
func signupResultFor(waitErr error) (signupResult, error) {
	switch {
	case onboarding.RejectionReason(waitErr) == onboarding.ReasonAlreadyOnboarded:
		// Not a failure: the user can log in to the account they already have.
		return signupResult{Status: signupStatusExistingAccount}, nil
	case waitErr != nil:
		return signupResult{}, signupRejectionError(waitErr)
	default:
		return signupResult{Status: signupStatusReady}, nil
	}
}

// signupRejectionMessages are what the user should do when the onboarding
// service refuses the signup for a known reason.
var signupRejectionMessages = map[string]string{
	onboarding.ReasonTrialSignupUnavailable:  "sign-up from the CLI isn't available right now; try again later",
	onboarding.ReasonBrowserSignupInProgress: "you have a sign-up in progress in the browser; finish it there, then run `temporal cloud login`",
	onboarding.ReasonTrialSignupCancelled:    "your sign-up was cancelled; contact Temporal support",
}

// signupRejectionError replaces a known signup refusal with a message saying
// what to do, and returns any other error unchanged.
func signupRejectionError(err error) error {
	if msg, ok := signupRejectionMessages[onboarding.RejectionReason(err)]; ok {
		return NewFriendlyError(msg, err)
	}
	return err
}

// connectionAuthParams maps a connection value to Auth0 authorize parameters,
// the same way the /get-cloud sign-up buttons do.
func (c *CloudSignupCommand) connectionAuthParams(connection string) []oauth2.AuthCodeOption {
	switch connection {
	case "google":
		return []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("connection", "google-oauth2")}
	case "microsoft":
		// The Microsoft connection is named differently per tenant
		// (microsoft-v2 in prod, microsoft elsewhere), mirroring the website.
		name := "microsoft"
		if c.Domain == "login.tmprl.cloud" {
			name = "microsoft-v2"
		}
		return []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("connection", name)}
	}

	var params []oauth2.AuthCodeOption
	if connection == "password" {
		params = append(params, oauth2.SetAuthURLParam("connection", "Username-Password-Authentication"))
	}
	if !c.Resume {
		// Our login page has no sign-up link, so a new user needs the sign-up
		// screen. With no connection it also has the Google and Microsoft buttons.
		params = append(params, oauth2.SetAuthURLParam("screen_hint", "signup"))
	}
	return params
}

func (c *CloudSignupCommand) dialOnboarding(tokenSource oauth2.TokenSource) (*grpc.ClientConn, error) {
	transport := credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	if c.OnboardingInsecure {
		transport = insecure.NewCredentials()
	}
	conn, err := grpc.NewClient(
		c.OnboardingAddress,
		grpc.WithTransportCredentials(transport),
		grpc.WithPerRPCCredentials(bearerTokenCredentials{
			tokenSource:   tokenSource,
			requireSecure: !c.OnboardingInsecure,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to onboarding service: %w", err)
	}
	return conn, nil
}

// bearerTokenCredentials attaches an OAuth access token to each RPC. Unlike
// grpc/credentials/oauth.TokenSource, it can be used without TLS so the
// command can reach a local onboarding service.
type bearerTokenCredentials struct {
	tokenSource   oauth2.TokenSource
	requireSecure bool
}

func (b bearerTokenCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	token, err := b.tokenSource.Token()
	if err != nil {
		return nil, fmt.Errorf("failed to get access token: %w", err)
	}
	return map[string]string{"authorization": "Bearer " + token.AccessToken}, nil
}

func (b bearerTokenCredentials) RequireTransportSecurity() bool {
	return b.requireSecure
}
