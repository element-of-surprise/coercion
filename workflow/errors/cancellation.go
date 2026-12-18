package errors

// NoLocalRun means the Plan is Running in storage but this Workstream has no run to signal.
var NoLocalRun = New("plan has no local run to cancel")
