# send a command to one client, whatever filter is set
cc with-filter uuid=99d2c66f-7e8f-4a26-af92-3876284d33f5 exec hostname

# quote the filter to give more than one field
cc with-filter "os=linux ip=10.0.0.0/24" send script.sh

# send a command to every client, whatever filter is set
cc with-filter all exec uptime
