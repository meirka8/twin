package twin

import "path/filepath"

// repoRoot is the repository's top folder as seen from this package's folder, where go test
// runs the tests. The documents the tests check and regenerate (DOCUMENTATION.md, README.md,
// docs/, twin-fm.1) live there.
const repoRoot = "../.."

// atRoot names a file or folder at the top of the repository.
func atRoot(name string) string { return filepath.Join(repoRoot, filepath.FromSlash(name)) }
