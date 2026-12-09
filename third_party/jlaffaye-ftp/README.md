# jlaffaye/ftp v0.2.4, patched for FTPort

Copy of github.com/jlaffaye/ftp v0.2.4 (ISC license, see LICENSE), used through the
`replace` directive in FTPort's go.mod. Tests and the testify dependency are left out.

The only change is in `parse.go` (`parseNextRFC3659ListLine`): MLSD/MLST entries with
`type=OS.unix=symlink` or `type=OS.unix=slink:<target>` (ProFTPD) become `EntryTypeLink`.
Upstream maps only `dir`/`cdir`/`pdir`/`file`, so links looked like plain files.

To update: copy the non-test files of the new version here and apply the patch again.
