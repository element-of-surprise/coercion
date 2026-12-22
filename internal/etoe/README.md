# End to end tests

## Running

### Sqlite

`go test .`

This will also run recovery tests. These tests validate that our recovery of objects in inconsistent states work. This test is valid no matter what the storage is.

### CosmosDB

go test . -vault=cosmosdb -collection-name="[a collection name]" -db-name="[your db name]" -container-name="[choose one]" -cosmos_url="[the cosmos url]"

### Azblob

`go test . -count=1 -vault=azblob -azblob_url=https://<account>.blob.core.windows.net/ -blob_prefix=<test-prefix>`

Use a dedicated test prefix: the retention test deletes containers under it. If you also run
`go test ./previous` concurrently, give that run a different prefix.
