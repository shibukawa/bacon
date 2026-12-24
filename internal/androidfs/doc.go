// Package androidfs reads what Android's images are made of, without
// unpacking them to disk: sparse images, GPT disks, super partitions
// (dynamic partitions, LP metadata), vendor_boot images, and the ext4 and
// EROFS file systems of their partitions and APEXes, with the SELinux
// labels of their files. Everything is an io.ReaderAt over the bytes of
// the download, so a partition is read where it is.
package androidfs
