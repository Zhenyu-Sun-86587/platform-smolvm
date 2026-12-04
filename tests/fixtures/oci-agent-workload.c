#define _POSIX_C_SOURCE 200809L
#include <errno.h>
#include <fcntl.h>
#include <netdb.h>
#include <signal.h>
#include <stdio.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

static volatile sig_atomic_t stop_signal;

static void remember_stop_signal(int signal)
{
    stop_signal = signal;
}

static int observe(void)
{
    char record[256];
    FILE *progress = fopen("/witness/progress", "r");
    if (progress == NULL)
        return 1;
    char *line = fgets(record, sizeof(record), progress);
    fclose(progress);
    return line == NULL || fputs(line, stdout) == EOF;
}

static void connect_timed_out(int signal)
{
    (void)signal;
    _exit(write(STDOUT_FILENO, "blocked\n", 8) != 8);
}

static int display_resolver(void)
{
    FILE *resolver = fopen("/etc/resolv.conf", "r");
    if (resolver == NULL) {
        perror("/etc/resolv.conf");
        return 1;
    }
    char line[256];
    while (fgets(line, sizeof(line), resolver) != NULL)
        fputs(line, stdout);
    int failed = ferror(resolver);
    return fclose(resolver) != 0 || failed;
}

static int connect_probe(const char *target, const char *port)
{
    struct sigaction timeout = { .sa_handler = connect_timed_out };
    sigemptyset(&timeout.sa_mask);
    if (sigaction(SIGALRM, &timeout, NULL) < 0)
        return 1;
    alarm(5);
    struct addrinfo hint = { .ai_family = AF_INET, .ai_socktype = SOCK_STREAM };
    struct addrinfo *addresses = NULL;
    int received = 0;
    int lookup = getaddrinfo(target, port, &hint, &addresses);
    if (lookup == 0) {
        for (struct addrinfo *address = addresses; address != NULL; address = address->ai_next) {
            int fd = socket(address->ai_family, address->ai_socktype, address->ai_protocol);
            if (fd < 0)
                continue;
            char response = 0;
            if (connect(fd, address->ai_addr, address->ai_addrlen) == 0 &&
                write(fd, "k\n", 2) == 2 && read(fd, &response, 1) == 1 && response == 'k')
                received = 1;
            close(fd);
            if (received)
                break;
        }
        freeaddrinfo(addresses);
        if (!received)
            fprintf(stderr, "Resolved %s but TCP exchange failed: %s\n", target, strerror(errno));
    } else
        fprintf(stderr, "DNS for %s: %s\n", target, gai_strerror(lookup));
    alarm(0);
    return puts(received ? "connected" : "blocked") == EOF;
}

int main(int argc, char **argv)
{
    if (argc == 2 && strcmp(argv[1], "observe") == 0)
        return observe();
    if (argc == 2 && strcmp(argv[1], "resolver") == 0)
        return display_resolver();
    if (argc == 4 && strcmp(argv[1], "connect") == 0)
        return connect_probe(argv[2], argv[3]);
    if (argc != 3 || strcmp(argv[1], "run") != 0)
        return 2;

    if (mkdir("/witness", 0700) != 0 && errno != EEXIST)
        return 1;
    int pid = getpid();
    struct sigaction stop = { .sa_handler = remember_stop_signal };
    if (sigemptyset(&stop.sa_mask) != 0 || sigaction(SIGUSR1, &stop, NULL) != 0)
        return 1;
    int once = open("/witness/started", O_WRONLY | O_CREAT | O_EXCL, 0644);
    if (once < 0) {
        int again = open("/witness/duplicate", O_WRONLY | O_CREAT, 0644);
        if (again >= 0)
            close(again);
        return 1;
    }
    if (dprintf(once, "%s %d\n", argv[2], pid) < 0 || close(once) != 0)
        return 1;

    const struct timespec interval = { .tv_nsec = 100000000 };
    for (unsigned long count = 1;; count++) {
        if (stop_signal || access("/witness/finish", F_OK) == 0) {
            FILE *done = fopen("/witness/exited", "w");
            if (done == NULL)
                return 1;
            int result = fprintf(done, "%s %d %d\n", argv[2], pid, (int)stop_signal);
            return fclose(done) != 0 || result < 0;
        }
        FILE *next = fopen("/witness/next", "w");
        if (next == NULL)
            return 1;
        int result = fprintf(next, "%s %d %lu\n", argv[2], pid, count);
        if (fclose(next) != 0 || result < 0 || rename("/witness/next", "/witness/progress") != 0)
            return 1;
        if (printf("A17_LOG %s %lu\n", argv[2], count) < 0 || fflush(stdout) != 0)
            return 1;
        nanosleep(&interval, NULL);
    }
}
