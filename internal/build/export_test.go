package build

// Test-only seams for the fake GitHub: its self-signed cert, and a look at
// the build temp dir just before it is removed.
func SetGitCAFile(b *Builder, path string)      { b.caFile = path }
func SetKeepTmp(b *Builder, f func(dir string)) { b.keepTmp = f }
