# send setup.bash (from minimega's -filepath directory) to all clients
cc send setup.bash

# execute it from the client's files directory
cc exec bash /tmp/miniccc/files/setup.bash

# wait for the responses: clients check in every five seconds
shell sleep 10

# list the commands, then read the output of the exec
cc commands
cc responses 2
