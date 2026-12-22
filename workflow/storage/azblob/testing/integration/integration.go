/*
This provides an integration test for the azblob storage implementation of the workflow storage interface.

This is almost the same as the integration test for CosmosDB, however it uses Azure Blob Storage instead and has
a few different flags for configuration.

TODO: Consider having one integration test that can be configured to use different storage backends.
*/

package main

import (
	"flag"
	"fmt"
	"log"
	"log/slog"
	"os"
	"time"

	"github.com/gostdlib/base/context"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/element-of-surprise/coercion/plugins/registry"
	"github.com/element-of-surprise/coercion/workflow"
	"github.com/element-of-surprise/coercion/workflow/storage"
	"github.com/element-of-surprise/coercion/workflow/storage/azblob"
	"github.com/element-of-surprise/coercion/workflow/storage/cosmosdb"
	"github.com/element-of-surprise/coercion/workflow/storage/sqlite/testing/plugins"
	"github.com/google/uuid"
	"github.com/kylelemons/godebug/pretty"
)

//+gocover:ignore:file No need to test fake store.

var (
	prefix   = flag.String("prefix", "coercion", "the blob storage prefix")
	endpoint = flag.String("endpoint", "", "the blob storage endpoint")
	msi      = flag.String("msi", "", "the identity with vmss contributor role. If empty, az login is used")
	teardown = flag.Bool("teardown", false, "teardown the blob storage after the test")
)

var zeroTime = time.Unix(0, 0)

var plan *workflow.Plan

func init() {
	flag.Parse()

	plan = cosmosdb.NewTestPlan()
	// A multiline description and a backslash, which blob metadata (sent as HTTP headers) cannot hold as is.
	plan.Descr = "integration test plan\nwith a second line and a \\ backslash"
}

var prettyConfig = pretty.Config{
	PrintStringers:      true,
	PrintTextMarshalers: true,
	SkipZeroFields:      true,
}

func main() {
	var err error

	defer func() {
		if err != nil {
			fmt.Println("Error:", err)
			os.Exit(1)
		}
	}()

	ctx := context.Background()
	logger := slog.Default()

	reg := registry.New()
	reg.Register(&plugins.CheckPlugin{})
	reg.Register(&plugins.HelloPlugin{})

	cred, err := msiCred(*msi)
	if err != nil {
		fatalErr(logger, "Failed to create credential: %v", err)
	}

	// Assume this is the public cloud
	args := azblob.Args{
		Prefix:        *prefix,
		Endpoint:      *endpoint,
		Cred:          cred,
		Reg:           reg,
		RetentionDays: 14,
	}
	vault, err := azblob.New(ctx, args)

	if err := vault.Create(ctx, plan); err != nil {
		fatalErr(logger, "Failed to create plan entry: %v", err)
	}

	if *teardown == true {
		defer func() {
			// Teardown the cosmosdb container
			if err := azblob.Teardown(ctx, *endpoint, *prefix, cred); err != nil {
				fatalErr(logger, "Failed to teardown: %v", err)
			}
		}()
	}

	results, err := vault.List(context.Background(), 0)
	if err != nil {
		fatalErr(logger, "Failed to list plan entries: %v", err)
	}
	for res := range results {
		if res.Err != nil {
			fatalErr(logger, "result err: %v", res.Err)
		}
	}

	filters := storage.Filters{
		ByIDs: []uuid.UUID{
			plan.ID,
		},
		ByStatus: []workflow.Status{
			workflow.Running,
		},
	}
	var resultCount int
	results, err = vault.Search(context.Background(), filters)
	if err != nil {
		fatalErr(logger, "Failed to list plan entries: %v", err)
	}
	for res := range results {
		resultCount++
		if res.Err != nil {
			fatalErr(logger, "result err: %v", res.Err)
		}
	}
	if resultCount != 1 {
		fatalErr(logger, "expected 1 search result, got %d", resultCount)
	}

	result, err := vault.Read(ctx, plan.ID)
	if err != nil {
		fatalErr(logger, "Failed to read plan entry: %v", err)
	}

	if diff := comparePlans(plan, result); diff != "" {
		fatalErr(logger, "before update: mismatch in submitted and returned plan with ID %s: returned plan: -want/+got:\n%s", plan.ID, diff)
	}

	state := plan.State.Get()
	state.Status = workflow.Completed
	plan.State.Set(state)
	if err := vault.UpdatePlan(ctx, plan); err != nil {
		fatalErr(logger, "Failed to update plan entry: %v", err)
	}

	result, err = vault.Read(ctx, plan.ID)
	if err != nil {
		fatalErr(logger, "Failed to read plan entry: %v", err)
	}
	if diff := comparePlans(plan, result); diff != "" {
		fatalErr(logger, "after update: mismatch in submitted and returned plan with ID %s: returned plan: -want/+got:\n%s", plan.ID, diff)
	}
	log.Println("Integration test completed successfully.")
}

func comparePlans(want, got *workflow.Plan) string {
	// Plan.Equal treats nil and empty metadata as equal.
	if len(want.Meta) == 0 && len(got.Meta) == 0 {
		got.Meta = want.Meta
	}
	return prettyConfig.Compare(want, got)
}

// msiCred returns a managed identity credential.
func msiCred(msi string) (azcore.TokenCredential, error) {
	if msi != "" {
		msiResc := azidentity.ResourceID(msi)
		msiOpts := azidentity.ManagedIdentityCredentialOptions{ID: msiResc}
		cred, err := azidentity.NewManagedIdentityCredential(&msiOpts)
		if err != nil {
			return nil, err
		}
		return cred, nil
	}
	// Otherwise, allow authentication via az login
	// Need following roles azblob roles:
	// - Storage Blob Data Contributor
	azOptions := &azidentity.AzureCLICredentialOptions{}
	azCred, err := azidentity.NewAzureCLICredential(azOptions)
	if err != nil {
		return nil, fmt.Errorf("creating az cli credential: %s", err)
	}

	log.Println("Authentication is using az cli token.")
	return azCred, nil
}

func fatalErr(logger *slog.Logger, msg string, args ...any) {
	s := fmt.Sprintf(msg, args...)
	logger.Error(s, "fatal", "true")
	os.Exit(1)
}
