// The runtime.md §17 calls pjdfstest and fsx do not make. Run in an empty
// directory on the Volume; prints "probe <name>" for each one that fails.
// fifo_commit only creates the FIFO: the test checks the commit carried it.
#include <fcntl.h>
#include <linux/fs.h>
#include <stdio.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <unistd.h>

#define MIB (1 << 20)

static int put(const char *name, const char *s) {
	int fd = open(name, O_CREAT | O_TRUNC | O_WRONLY, 0644);
	int ok = fd >= 0 && write(fd, s, strlen(s)) == (ssize_t)strlen(s);
	return close(fd) == 0 && ok;
}

static int is(const char *name, const char *s) {
	char buf[16] = {0};
	int fd = open(name, O_RDONLY);
	ssize_t n = read(fd, buf, sizeof buf - 1);
	close(fd);
	return n >= 0 && strcmp(buf, s) == 0;
}

static int rename_exchange(void) {
	return put("a", "a") && put("b", "b") &&
	       syscall(SYS_renameat2, AT_FDCWD, "a", AT_FDCWD, "b", RENAME_EXCHANGE) == 0 &&
	       is("a", "b") && is("b", "a");
}

static int o_tmpfile(void) {
	char path[64];
	int fd = open(".", O_TMPFILE | O_RDWR, 0644);
	if (fd < 0 || write(fd, "t", 1) != 1)
		return 0;
	snprintf(path, sizeof path, "/proc/self/fd/%d", fd);
	int ok = linkat(AT_FDCWD, path, AT_FDCWD, "tmpfile", AT_SYMLINK_FOLLOW) == 0;
	close(fd);
	return ok && is("tmpfile", "t");
}

// sparse is 4 KiB of data, a hole, then 4 KiB of data at 1 MiB.
static int sparse(void) {
	static char block[4096];
	int fd = open("sparse", O_CREAT | O_TRUNC | O_RDWR, 0644);
	if (fd < 0 || pwrite(fd, block, sizeof block, 0) != sizeof block ||
	    pwrite(fd, block, sizeof block, MIB) != sizeof block)
		return -1;
	return fd;
}

static int seek_hole(void) {
	int fd = sparse();
	return fd >= 0 && lseek(fd, 0, SEEK_HOLE) == 4096;
}

static int seek_data(void) {
	int fd = sparse();
	return fd >= 0 && lseek(fd, 8192, SEEK_DATA) == MIB;
}

static int st_blocks(void) {
	struct stat st;
	int fd = sparse();
	return fd >= 0 && fstat(fd, &st) == 0 && st.st_blocks * 512 < MIB;
}

static int fifo_commit(void) {
	return mkfifo("fifo", 0644) == 0;
}

int main(void) {
	struct {
		const char *name;
		int (*run)(void);
	} probes[] = {
		{"rename_exchange", rename_exchange}, {"o_tmpfile", o_tmpfile},
		{"seek_hole", seek_hole}, {"seek_data", seek_data},
		{"st_blocks", st_blocks}, {"fifo_commit", fifo_commit},
	};
	for (size_t i = 0; i < sizeof probes / sizeof probes[0]; i++)
		if (!probes[i].run())
			printf("probe %s\n", probes[i].name);
	return 0;
}
