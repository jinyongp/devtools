package dockermode

import "os"

func socketGroup(os.FileInfo) (int, bool) { return 0, false }
