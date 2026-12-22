package build

// Test-only seam: a look at the build temp dir just before it is removed.
func SetKeepTmp(b *Builder, f func(dir string)) { b.keepTmp = f }
