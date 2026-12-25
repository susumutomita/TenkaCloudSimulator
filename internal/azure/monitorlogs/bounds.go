package monitorlogs

import (
	"time"

	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/kusto"
)

// The bounds of the simulator. Only maxUpload is that of Azure.
const (
	maxUpload = 1 << 20
	// maxUnpacked is more than the 1 MB of Azure: the official Python client
	// fills a request up to it without the commas between the records.
	maxUnpacked    = 2 << 20
	maxQuery       = 256 << 10
	maxTableRows   = 100_000
	maxTableBytes  = 16 << 20
	maxStoredBytes = 64 << 20
	// maxAdded is what one request adds to all tables: records with few members
	// get longer in a table with many columns.
	maxAdded = 16 << 20
	// chunkBytes is where a new row of the state file begins, so that a query
	// reads the records in small parts.
	chunkBytes = 256 << 10
	rowBytes   = 256 // is counted for every row of the state file besides its records
	// maxText is the longest text of one value. Azure cuts longer ones too.
	maxText = kusto.MaxText

	maxComputing  = 2
	maxTime       = 10 * time.Second
	uploadWork    = 1 << 28
	queryWork     = 1 << 30
	queryHeld     = 64 << 20
	maxResultRows = 10_000
	maxResult     = 16 << 20
)

// Bounds describes what the data planes do not do.
var Bounds = []string{
	"Only the configured local Azure owner may call them. No Microsoft Entra token, role or table-level access is checked, and there is no data collection endpoint, private link or agent.",
	"Records go to the custom tables that a data collection rule of the kind Direct names. A request takes at most 1 MiB, and 2 MiB after decompression, and is stored as a whole or not at all, without the delay of Azure.",
	"A table keeps at most 100,000 records and 16 MiB, and all tables together 64 MiB. A request over that is refused with 409; records leave with their retention period, their table or their workspace.",
	"A query runs for at most 10 seconds and returns at most 10,000 rows and 16 MiB; a longer result is cut and has the error PartialError. Two requests compute at a time. What a query reads, makes and keeps is limited too.",
	"The query language is a part of KQL: where, project (with -away, -keep and -rename), extend, distinct, summarize, sort, top, take, count, join, union, print, range, datatable, let, toscalar and materialize, with the common functions. Everything else is refused with its line and column.",
	"dcount is exact, a column of the type dynamic is returned as JSON text, and summarize, distinct and join do not take a dynamic key. render is accepted and draws nothing.",
	"Batches, queries for a resource or over several workspaces, statistics and visualizations are refused.",
}
