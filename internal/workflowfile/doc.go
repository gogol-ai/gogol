// Package workflowfile reads a workflow from its YAML file into the model
// of package workflow: Parse decodes the file, rejects what it does not
// know, applies the defaults and validates the result, and LoadSchemas
// reads the result schemas the file names. The model itself, which a run's
// snapshot stores, knows nothing of YAML or of files.
package workflowfile
