#include <libproc.h>
#include <sys/resource.h>
#include <sys/wait.h>
#include <unistd.h>
#include <stdio.h>
#include <stdlib.h>
#include <errno.h>
#include <time.h>
#include <signal.h>
int main(int argc,char **argv){
 if(argc<3)return 2;
 struct timespec a,b;clock_gettime(CLOCK_MONOTONIC,&a);
 pid_t pid=fork();if(pid<0)return 3;if(pid==0){execv(argv[2],&argv[2]);_exit(127);}
 signal(SIGINT,SIG_IGN);signal(SIGTERM,SIG_IGN);
 char pidpath[4096];snprintf(pidpath,sizeof(pidpath),"%s.pid",argv[1]);FILE *pf=fopen(pidpath,"wx");if(!pf){kill(pid,SIGKILL);waitpid(pid,NULL,0);return 9;}fprintf(pf,"%d\n",pid);fclose(pf);
 siginfo_t info={0};if(waitid(P_PID,pid,&info,WEXITED|WNOWAIT))return 4;
 struct rusage_info_v4 usage={0};int meter=proc_pid_rusage(pid,RUSAGE_INFO_V4,(rusage_info_t*)&usage);int meter_errno=errno;
 struct rusage ru={0};int status=0;if(wait4(pid,&status,0,&ru)<0)return 5;
 clock_gettime(CLOCK_MONOTONIC,&b);double secs=b.tv_sec-a.tv_sec+(b.tv_nsec-a.tv_nsec)/1e9;
 FILE *out=fopen(argv[1],"wx");if(!out)return 6;
 fprintf(out,"{\"pid\":%d,\"wait_status\":%d,\"exit_code\":%d,\"physical_meter_status\":%d,\"physical_meter_errno\":%d,\"terminal_diskio_bytes\":%llu,\"terminal_logical_bytes\":%llu,\"lifetime_peak_rss_bytes\":%ld,\"process_seconds\":%.9f}\n",pid,status,WIFEXITED(status)?WEXITSTATUS(status):-1,meter,meter_errno,usage.ri_diskio_byteswritten,usage.ri_logical_writes,ru.ru_maxrss,secs);fclose(out);
 if(meter)return 7;return WIFEXITED(status)?WEXITSTATUS(status):8;
}
