#include <errno.h>
#include <fcntl.h>
#include <signal.h>
#include <stdio.h>
#include <sys/time.h>
#include <unistd.h>

static volatile sig_atomic_t delivered;
static char page_cache[1024 * 1024];

static void tick(int signo)
{
    (void)signo;
    delivered = 1;
}

static long long current(const char *leaf)
{
    char path[256];
    long long charge = -1;
    if (snprintf(path, sizeof path, "%s/memory.current", leaf) >= (int)sizeof path)
        return -1;
    FILE *file = fopen(path, "r");
    if (!file)
        return -1;
    if (fscanf(file, "%lld", &charge) != 1)
        charge = -1;
    fclose(file);
    return charge;
}

int main(int argc, char **argv)
{
    char path[256];
    if (argc != 3 || snprintf(path, sizeof path, "%s/memory.reclaim", argv[1]) >= (int)sizeof path)
        return 1;
    int cache = open(argv[2], O_CREAT | O_EXCL | O_WRONLY, 0600);
    if (cache < 0)
        return 1;
    for (int i = 0; i < 256; i++)
        if (write(cache, page_cache, sizeof page_cache) != (ssize_t)sizeof page_cache)
            return 1;
    if (fsync(cache) || close(cache))
        return 1;

    int control = open(path, O_WRONLY);
    struct sigaction action = {.sa_handler = tick};
    struct itimerval timer = {.it_interval = {0, 50}, .it_value = {0, 50}};
    struct itimerval stop = {0};
    const char request[] = "1073741824 swappiness=0";
    long long before = current(argv[1]);
    if (control < 0 || sigemptyset(&action.sa_mask) || sigaction(SIGALRM, &action, NULL) ||
        setitimer(ITIMER_REAL, &timer, NULL))
        return 1;
    ssize_t n = write(control, request, sizeof request - 1);
    int err = n < 0 ? errno : 0;
    if (setitimer(ITIMER_REAL, &stop, NULL))
        return 1;
    printf("signal witness: delivered=%d memory.reclaim errno=%d EINTR=%s chargeBefore=%lld chargeAfter=%lld\n",
           delivered, err, err == EINTR ? "observed" : "not observed", before, current(argv[1]));
    return close(control) != 0;
}
