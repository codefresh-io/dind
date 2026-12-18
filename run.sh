#!/bin/bash

echo "Entering $0 at $(date) "

# It is required to keep this block at the top of the script!
# All processes started by this script must be moved to `./init` group on cgroup v2.
if [ ! -f /sys/fs/cgroup/cgroup.controllers ]; then
  echo "Using cgroup v1"
else
  echo "Using cgroup v2"
  CURRENT_CGROUP=$(cat /proc/self/cgroup | sed 's/0:://')
  CURRENT_CGROUP_PATH="/sys/fs/cgroup/${CURRENT_CGROUP}"
  echo "Current cgroup: ${CURRENT_CGROUP}"

  # Move the processes from the current group to the `./init` group,
  # otherwise the current group will become of type "domain threaded",
  # and it will not be possible to enable required controllers for DinD group.
  # Ref: https://github.com/moby/moby/blob/38805f20f9bcc5e87869d6c79d432b166e1c88b4/hack/dind#L28-L38
  echo "Creating init cgroup ${CURRENT_CGROUP_PATH}/init"
  mkdir -p ${CURRENT_CGROUP_PATH}/init
  echo "Moving existing processes from ${CURRENT_CGROUP_PATH} to ${CURRENT_CGROUP_PATH}/init"
  xargs -rn1 < ${CURRENT_CGROUP_PATH}/cgroup.procs > ${CURRENT_CGROUP_PATH}/init/cgroup.procs || :
  echo "Done moving existing processes from ${CURRENT_CGROUP_PATH} to ${CURRENT_CGROUP_PATH}/init"

  # Set `memory.oom.group=0` to disable killing all processes in cgroup at once on OOM.
  # if all processes are killed at once, the system will not be able to detect this event;
  # instead, we expect separate pipeline steps to be killed if total consumptions exceed limits.
  MEMORY_OOM_GROUP="${CURRENT_CGROUP_PATH}/memory.oom.group"
  echo "Ensuring memory.oom.group is set to 0 to disable killing all processes in cgroup at once on OOM"
  echo "0" > "${MEMORY_OOM_GROUP}"
  echo "Current memory.oom.group value: $(cat "${MEMORY_OOM_GROUP}")"
fi

DIR=$(dirname $0)

DOCKERD_DATA_ROOT=${DOCKERD_DATA_ROOT:-/var/lib/docker}
DIND_VOLUME_STAT_DIR=${DIND_VOLUME_STAT_DIR:-${DOCKERD_DATA_ROOT}/dind-volume}
DIND_VOLUME_CREATED_TS_FILE=${DIND_VOLUME_STAT_DIR}/created
DIND_VOLUME_LAST_USED_TS_FILE=${DIND_VOLUME_STAT_DIR}/last_used
DIND_VOLUME_USED_BY_PODS_FILE=${DIND_VOLUME_STAT_DIR}/pods

DIND_IMAGES_LIB_DIR=${DIND_IMAGES_LIB_DIR:-"/opt/codefresh/dind/images-libs"}

mkdir -p ${DIND_VOLUME_STAT_DIR}
if [ ! -f ${DIND_VOLUME_STAT_DIR}/created ]; then
  echo "This is first usage of the dind-volume"
  date +%s > ${DIND_VOLUME_CREATED_TS_FILE}
fi

CURRENT_TS=$(date +%s)
echo ${CURRENT_TS} > ${DIND_VOLUME_LAST_USED_TS_FILE}

export POD_NAME=${POD_NAME:-$(hostname)}
echo "${POD_NAME} ${CURRENT_TS}" >> ${DIND_VOLUME_USED_BY_PODS_FILE}

write_termination_message() {
  local availableDiskSpaceKb=$(df ${DOCKERD_DATA_ROOT} | awk 'NR==2 {print $4}')
  echo -e "\nAvailable disk space of $DOCKERD_DATA_ROOT at $(date) is: ${availableDiskSpaceKb}KiB"

  echo "{\"availableDiskSpaceKb\": ${availableDiskSpaceKb}}" > /dev/termination-log
}

sigterm_trap(){
   echo "${1:-SIGTERM} received at $(date)"
   export SIGTERM=1
   CURRENT_TS=$(date +%s)
   echo ${CURRENT_TS} > ${DIND_VOLUME_LAST_USED_TS_FILE}

   #### Saving Current Docker events
   DOCKER_EVENTS_DIR=${DIND_VOLUME_STAT_DIR}/events
   mkdir -p ${DOCKER_EVENTS_DIR}
   DOCKER_EVENTS_FILE="${DOCKER_EVENTS_DIR}"/${CURRENT_TS}
   DOCKER_EVENTS_FORMAT='{{ json . }}'
   echo -e "\nSaving current docker events to ${DOCKER_EVENTS_FILE} "
   docker events --until 0s --format "${DOCKER_EVENTS_FORMAT}" > "${DOCKER_EVENTS_FILE}"

   if [[ -n "${CLEANER_AGENT_PID}" ]]; then
      echo "killing CLEANER_AGENT_PID ${CLEANER_AGENT_PID}"
      kill $CLEANER_AGENT_PID
   fi

   if [[ -n "${CLEAN_DOCKER}" ]]; then
     echo "Starting Cleaner"
     ${DIR}/cleaner/docker-clean.sh
   fi

   echo "Cleaning old events files"
   find ${DOCKER_EVENTS_DIR} -type f -mtime +10 -exec rm -fv {} \;

   echo "killing MONITOR_PID ${MONITOR_PID}"
   kill $MONITOR_PID

   echo "killing DOCKERD_PID ${DOCKERD_PID}"
   kill $DOCKERD_PID
   sleep 2

   if [[ -n "${USE_DIND_IMAGES_LIB}" && "${USE_DIND_IMAGES_LIB}" != "false" && -n "${DOCKERD_DATA_ROOT}" ]]; then
     echo "We used DIND_IMAGES_LIB directory, removing DOCKERD_DATA_ROOT = ${DOCKERD_DATA_ROOT}"
     time rm -rf ${DOCKERD_DATA_ROOT}
   fi

   if [[ -n "${WRITE_TERMINATION_MESSAGE}" ]]; then
     echo "Writing termination message"
     write_termination_message
   fi

   echo "Running processes: "
   ps -ef
   echo "Exiting at $(date) "
}
trap sigterm_trap SIGTERM SIGINT

# Starting run daemon
rm -fv /var/run/docker.pid
mkdir -p /var/run/codefresh

# Setup Client certificate ca
if [[ -n "${CODEFRESH_CLIENT_CA_DATA}" ]]; then
  CODEFRESH_CLIENT_CA_FILE=${CODEFRESH_CLIENT_CA_FILE:-/etc/ssl/cf-client/ca.pem}
  mkdir -pv $(dirname ${CODEFRESH_CLIENT_CA_FILE} )
  echo ${CODEFRESH_CLIENT_CA_DATA} | base64 -d >> ${CODEFRESH_CLIENT_CA_FILE}
fi

# creating daemon json
if [[ ! -f /etc/docker/daemon.json ]]; then
  DAEMON_JSON=${DAEMON_JSON:-default-daemon.json}
  mkdir -p /etc/docker
  cp -v ${DIR}/docker/${DAEMON_JSON} /etc/docker/daemon.json
fi
echo "$(date) - Starting dockerd with /etc/docker/daemon.json: "
cat /etc/docker/daemon.json

# Docker registry self-signed Certs - workaround for problem where kubernetes cannot mount
for cc in $(find /etc/docker/certs.d -type d -maxdepth 1)
do
  echo "Trying to process Registery Self-Signed certs dir $cc "
  ls -l "${cc}"
  NEW_CERTS_DIR=$(echo $cc | sed -E 's/(.*)_([0-9]+)/\1\:\2/g')

  if [[ "${cc}" != "${NEW_CERTS_DIR}" ]]; then
    echo "Creating Registry Registery Self-Signed certs dir ${NEW_CERTS_DIR}"
    mkdir -pv "${NEW_CERTS_DIR}"
    cp -vrfL "${cc}"/{ca.crt,client.key,client.cert} "${NEW_CERTS_DIR}"/
  fi
done

#DOCKERD_PARAMS=""
if [[ -n "${USE_DIND_IMAGES_LIB}" && "${USE_DIND_IMAGES_LIB}" != "false" ]]; then
   mkdir -p ${DIND_IMAGES_LIB_DIR}/../pods
   DOCKERD_DATA_ROOT=$(realpath ${DIND_IMAGES_LIB_DIR}/..)/pods/${POD_NAME}
   echo "USE_DIND_IMAGES_LIB is set - using --data-root ${DOCKERD_DATA_ROOT} "
   # looking for first available
   for ii in $(find ${DIND_IMAGES_LIB_DIR} -mindepth 1 -maxdepth 1 -type d | grep -E 'lib-[[:digit:]]{1,3}$')
   do
     echo "Trying to use image-lib-dir $ii ... "
     [[ -d "${DOCKERD_DATA_ROOT}" ]] && rm -rf "${DOCKERD_DATA_ROOT}"
     mv $ii "${DOCKERD_DATA_ROOT}" && \
     DOCKERD_PARAMS="${DOCKERD_PARAMS} --data-root ${DOCKERD_DATA_ROOT}" && \
     export DOCKERD_DATA_ROOT && \
     echo "Successfully moved ${ii} to ${DOCKERD_DATA_ROOT} " && \
     break
   done
fi

# gVisor sandbox setup. Use it only in gVisor: in a privileged runc container, the maxkeys write changes the host setting.
# Ref: https://gvisor.dev/docs/tutorials/docker-in-gvisor/
# Ref: https://github.com/google/gvisor/blob/master/images/basic/docker/start-dockerd.sh
if [[ -n "${USE_GVISOR}" && "${USE_GVISOR}" != "false" ]]; then
  # gVisor limits the number of keys to 200 and never frees them, and runc creates a session keyring for each container.
  # Set the Linux default for root (kernel.keys.root_maxkeys).
  echo 1000000 > /proc/sys/kernel/keys/maxkeys
  # dockerd must run without iptables, so set up NAT for the nested containers here.
  GVISOR_DEV=$(ip route | awk '$1 == "default" { for (i = 2; i < NF; i++) if ($i == "dev") { print $(i + 1); exit } }')
  GVISOR_ADDR=$(ip -4 addr show dev "${GVISOR_DEV}" | awk '$1 == "inet" { split($2, a, "/"); print a[1]; exit }')
  # Match the pod MTU, so that packets between the nested bridge and the pod interface are not fragmented.
  GVISOR_MTU=$(ip link show dev "${GVISOR_DEV}" | awk '{ for (i = 1; i < NF; i++) if ($i == "mtu") { print $(i + 1); exit } }')
  echo "USE_GVISOR is set - maxkeys: $(cat /proc/sys/kernel/keys/maxkeys), dev: ${GVISOR_DEV}, addr: ${GVISOR_ADDR}, mtu: ${GVISOR_MTU}"
  echo 1 > /proc/sys/net/ipv4/ip_forward
  iptables -t nat -A POSTROUTING -o "${GVISOR_DEV}" -p tcp -j SNAT --to-source "${GVISOR_ADDR}"
  iptables -t nat -A POSTROUTING -o "${GVISOR_DEV}" -p udp -j SNAT --to-source "${GVISOR_ADDR}"
  DOCKERD_PARAMS="${DOCKERD_PARAMS} --iptables=false --ip6tables=false ${GVISOR_MTU:+--mtu=${GVISOR_MTU}}"
fi
echo "DOCKERD_PARAMS = ${DOCKERD_PARAMS}"

### start docker with retry
DOCKERD_PID_FILE=/var/run/docker.pid
DOCKERD_PID_MAXWAIT=${DOCKERD_PID_MAXWAIT:-20}
DOCKERD_LOCK_MAXWAIT=${DOCKERD_LOCK_MAXWAIT:-60}
DOCKER_UP_MAXWAIT=${DOCKERD_UP_MAXWAIT:-90}
# Set to "true" to use the containerd image store instead of the graph driver.
# The containerd image store skips xattrs that the filesystem does not support, for example "security.capability" in gVisor.
DOCKERD_CONTAINERD_SNAPSHOTTER=${DOCKERD_CONTAINERD_SNAPSHOTTER:-false}
while true
do
  [[ -n "${SIGTERM}" ]] && break
  echo "Starting docker ..."
  if [[ -f ${DOCKERD_PID_FILE} ]] || pgrep -l dockerd ; then
      DOCKERD_PID=$(cat ${DOCKERD_PID_FILE})
      echo "  Waiting for dockerd pid ${DOCKERD_PID_FILE} to exit ..."
      CNT=0
      pkill dockerd
      while pgrep -l dockerd
      do
        [[ -n "${SIGTERM}" ]] && break 2
        (( CNT++ ))
        echo ".... old dockerd is still running - $(date)"
        if [[ ${CNT} -ge 120 ]]; then
          echo "Killing old dockerd"
          pkill -9 dockerd
          break
        fi
        sleep 1
      done
      rm -fv ${DOCKERD_PID_FILE}
  fi

  echo "$(date) - Checking if other dockerd running on same /var/lib/docker by check locks on containerd/daemon/io.containerd.metadata.v1.bolt/meta.db "
  CONTEINERD_DB=${DOCKERD_DATA_ROOT}/containerd/daemon/io.containerd.metadata.v1.bolt/meta.db
  if [[ -f ${CONTEINERD_DB} ]]; then
    echo "Checking if another dockerd is running on same ${DOCKERD_DATA_ROOT} boltdb $CONTEINERD_DB is locked"
    CNT=0
    while ! bbolt check ${CONTEINERD_DB}
    do
      [[ -n "${SIGTERM}" ]] && break 2
      echo "$(date) - Waiting for containerd boltd ${CONTEINERD_DB}"
      (( CNT++ ))
      if (( CNT > ${DOCKERD_LOCK_MAXWAIT} )); then
        echo "  giving up and trying to start docker anyway Waited more than ${DOCKERD_LOCK_MAXWAIT}s for containerd boltdb unlock"
        break
      fi
      sleep 1
    done
  else
    echo "containerd db is not locked"
  fi

  echo "Starting dockerd"
  if [ ! -f /sys/fs/cgroup/cgroup.controllers ]; then
    dockerd --feature containerd-snapshotter=${DOCKERD_CONTAINERD_SNAPSHOTTER} ${DOCKERD_PARAMS} <&- &
  else
    # Explicitly set --cgroup-parent to prevent DinD containers escaping the pod cgroup on cgroup v2.
    dockerd --feature containerd-snapshotter=${DOCKERD_CONTAINERD_SNAPSHOTTER} --cgroup-parent "${CURRENT_CGROUP}/codefresh-dind" ${DOCKERD_PARAMS} <&- &
  fi

  echo "Waiting at most 20s for docker pid"
  CNT=0
  while ! test -f "${DOCKERD_PID_FILE}" || test -z "$(cat ${DOCKERD_PID_FILE})"
  do
    [[ -n "${SIGTERM}" ]] && break 2
    echo "$(date) - Waiting for docker pid file ${DOCKERD_PID_FILE}"
    (( CNT++ ))
    if (( CNT > ${DOCKERD_PID_MAXWAIT} )); then
      echo "Waited more than ${DOCKERD_PID_MAXWAIT}s for docker pid, retry dockerd start"
      continue 2
    fi
    sleep 1
  done

  echo "Waiting at most 2m for docker pid"
  CNT=0
  while ! docker ps
  do
    [[ -n "${SIGTERM}" ]] && break 2
    echo "$(date) - Waiting for docker running by check docker ps "
    (( CNT++ ))
    if (( CNT > ${DOCKER_UP_MAXWAIT} )); then
      echo "Waited more than ${DOCKER_UP_MAXWAIT}s for dockerd, retry dockerd start"
      continue 2
    fi
    sleep 1
  done
  echo "$(date) - dockerd has been started"
  break
done

# Starting monitor
${DIR}/monitor/start.sh  <&- &
MONITOR_PID=$!

# Starting cleaner agent
if [[ -z "${DISABLE_CLEANER_AGENT}" && -z "${SIGTERM}" ]]; then
  ${DIR}/cleaner/cleaner-agent.sh  <&- &
  CLEANER_AGENT_PID=$!
fi

DOCKERD_PID=$(cat /var/run/docker.pid)
echo "DOCKERD_PID = ${DOCKERD_PID}"
[[ -n "${SIGTERM}" ]] && kill $DOCKERD_PID
wait ${DOCKERD_PID}
